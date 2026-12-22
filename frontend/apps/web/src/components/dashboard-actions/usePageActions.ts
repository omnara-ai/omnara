import { type AgentChatScope, type UseAgentChatResult, useOmnaraClient } from '@omnara/react'
import { createCustomToolWorker, sdk } from '@omnara/sdk'
import { useRouter } from '@tanstack/react-router'
import { useEffectEvent, useLayoutEffect, useMemo, useRef, useState } from 'react'

import { isDashboardPage, type PageRouter } from '@/lib/dashboard-page'

import {
  approachWithCursor,
  cursorClickMs,
  pointWithCursor,
  press,
  pressWithCursor,
  releaseCursor,
  type Spot,
  wait,
} from './assistant-cursor'
import {
  createPageTools,
  type PageActionHost,
  type PageActionLimits,
  type PagePointer,
  type ScrollDirection,
  whoseCall,
} from './page-actions'
import { clickBlocker, describeOnPage, hitBelongsToControl, landmark } from './page-snapshot'
import {
  ActionRefused,
  type CapturedPage,
  capturePage,
  PageChanged,
  releasePreviousPages,
} from './page-view'

const pollMs = 150
const clickTakesEffectMs = 250
const pageSettlesMs = 3500
const ownershipKnownMs = 3000
const scrollSettlesMs = 150

async function until<T>(
  read: () => T | null,
  timeoutMs: number,
  signal: AbortSignal,
): Promise<T | null> {
  const deadline = Date.now() + timeoutMs
  for (;;) {
    signal.throwIfAborted()
    const value = read()
    if (value != null || Date.now() >= deadline) return value
    await wait(Math.min(pollMs, deadline - Date.now()), signal)
  }
}

function pageSettled(router: PageRouter): boolean {
  if (router.state.isLoading) return false
  const loading = document.querySelectorAll('main [data-slot="skeleton"], main .state-loading')
  return ![...loading].some(
    (element) => element.closest('[data-assistant-surface]') == null && element.checkVisibility(),
  )
}

async function pageSettlesAfterClick(router: PageRouter, limits: PageActionLimits) {
  await wait(Math.min(clickTakesEffectMs, limits.deadline - Date.now()), limits.signal)
  const settled = await until(
    () => {
      limits.page()
      return pageSettled(router) ? true : null
    },
    Math.min(pageSettlesMs, limits.deadline - Date.now()),
    limits.signal,
  )
  if (!settled) throw new PageChanged()
}

function pressDashboardLink(
  element: Element,
  spot: Spot,
  link: HTMLAnchorElement,
  router: PageRouter,
) {
  const href = link.href
  function navigate(event: MouseEvent) {
    if (event.target !== element || event.defaultPrevented) return
    event.preventDefault()
    if (link.href === href) router.history.push(link.pathname + link.search + link.hash)
  }
  window.addEventListener('click', navigate)
  try {
    press(element, spot)
  } finally {
    window.removeEventListener('click', navigate)
  }
}

export interface ChatWindow {
  minimize: () => boolean
  expand: () => void
}

export interface Surroundings {
  router: PageRouter | undefined
  chatWindow: ChatWindow
  whose: (call: { turnID: string; toolCallID: string }) => ReturnType<typeof whoseCall>
  loadEarlierConversation: () => void
  read: PageActionHost['read']
  point: (pointer: PagePointer) => void
}

const covered = {
  assistant: 'The assistant window covers this item. Ask the user to move the window to reveal it.',
  other: 'This item is out of view or covered. Ask the user to reveal it.',
}

function pointerTransparent(element: Element) {
  return getComputedStyle(element).pointerEvents === 'none'
}

function hitAt(
  element: Element,
  { x, y }: Spot,
  how: 'click' | 'point',
  visible?: DOMRectReadOnly,
): 'target' | keyof typeof covered {
  const hit = document.elementFromPoint(x, y)
  if (hit?.closest('[data-assistant-surface]')) return 'assistant'
  if (hit == null) return 'other'
  if (element.contains(hit))
    return how === 'point' || hitBelongsToControl(hit, element) ? 'target' : 'other'
  const passesThrough =
    how === 'point' &&
    visible != null &&
    x >= visible.left &&
    x < visible.right &&
    y >= visible.top &&
    y < visible.bottom &&
    hit.contains(element) &&
    pointerTransparent(element)
  return passesThrough ? 'target' : 'other'
}

function visibleBox(element: Element, signal: AbortSignal) {
  return new Promise<DOMRectReadOnly>((resolve, reject) => {
    const observer = new IntersectionObserver(([entry]) => {
      if (!entry) return
      observer.disconnect()
      signal.removeEventListener('abort', abort)
      resolve(entry.intersectionRect)
    })
    function abort() {
      observer.disconnect()
      reject(new DOMException('The page action was cancelled.', 'AbortError'))
    }
    signal.addEventListener('abort', abort, { once: true })
    if (signal.aborted) abort()
    else observer.observe(element)
  })
}

async function exposedSpot(
  element: Element,
  how: 'click' | 'point',
  signal: AbortSignal,
  minimizeChat: ChatWindow['minimize'],
  block: 'nearest' | 'center' = 'nearest',
): Promise<Spot> {
  signal.throwIfAborted()
  element.scrollIntoView({ block, inline: 'nearest', behavior: 'instant' })
  const box = await visibleBox(element, signal)
  let underAssistant = false
  if (box.width > 0 && box.height > 0) {
    for (const [x, y] of [
      [Math.min(0.5, 40 / box.width), 0.5],
      [0.5, 0.5],
      [0.1, 0.1],
      [0.9, 0.1],
      [0.1, 0.9],
      [0.9, 0.9],
    ] as const) {
      const spot = {
        x: Math.round(box.left + x * box.width),
        y: Math.round(box.top + y * box.height),
      }
      const hit = hitAt(element, spot, how, box)
      if (hit === 'target') return spot
      if (hit === 'assistant') underAssistant = true
    }
  }
  if (underAssistant) {
    if (minimizeChat()) return exposedSpot(element, how, signal, () => false)
    throw new ActionRefused(covered.assistant)
  }
  if (block === 'nearest') return exposedSpot(element, how, signal, minimizeChat, 'center')
  throw new ActionRefused(covered.other)
}

function canScroll(element: Element, direction: ScrollDirection) {
  if (!['auto', 'scroll'].includes(getComputedStyle(element).overflowY)) return false
  const { scrollTop, clientHeight, scrollHeight } = element
  return direction === 'up' ? scrollTop > 0 : scrollTop + clientHeight < scrollHeight - 1
}

export function pageActionHost(around: Surroundings): PageActionHost {
  const { router, chatWindow } = around
  return {
    page: (call) => {
      const owner = around.whose(call)
      if (owner.kind !== 'ours') throw new PageChanged()
      return owner.page
    },
    ours: async (call, { signal, deadline }) => {
      const whose = await until(
        () => {
          const known = around.whose(call)
          if (known.kind === 'unloaded') around.loadEarlierConversation()
          return known.kind === 'ours' || known.kind === 'another' ? known.kind : null
        },
        Math.min(ownershipKnownMs, deadline - Date.now()),
        signal,
      )
      return whose === 'ours'
    },
    read: around.read,
    click: async (target, limits) => {
      const { signal, deadline, stillWaiting } = limits
      const element = limits.page().resolve(target, 'click')
      const what = describeOnPage(element)
      if (router == null) throw new ActionRefused('Nothing can be clicked here.')
      const link = element.closest<HTMLAnchorElement>('a[href]')
      function assertClickable() {
        const blocker = clickBlocker(element)
        if (blocker === 'disabled') {
          throw new ActionRefused(`${what} is disabled, so nothing was clicked.`)
        }
        if (blocker === 'gone') {
          throw new ActionRefused(
            `${what} was no longer on the user's screen when the cursor reached it, so nothing was clicked.`,
          )
        }
        if (link != null) {
          if (link.origin !== window.location.origin || !isDashboardPage(router, link.pathname)) {
            throw new ActionRefused(`${what} leaves the dashboard. Give the user the link instead.`)
          }
          const target =
            link.getAttribute('target') ??
            document.querySelector<HTMLBaseElement>('base[target]')?.target
          if ((target && target.toLowerCase() !== '_self') || link.hasAttribute('download')) {
            throw new ActionRefused(
              `${what} opens outside the current page. Ask the user to click it.`,
            )
          }
        }
      }
      assertClickable()
      if (deadline - Date.now() < cursorClickMs + clickTakesEffectMs) {
        throw new ActionRefused(
          `There was no time left to click ${what}, so it was not clicked. Ask for it again.`,
        )
      }
      const from = router.history.location
      const chat = { minimized: false }
      try {
        const spot = await exposedSpot(
          element,
          'click',
          signal,
          () => (chat.minimized = chatWindow.minimize()),
        )
        await approachWithCursor(spot, signal)
        const [waiting] = await Promise.all([stillWaiting(), pressWithCursor(signal)])
        signal.throwIfAborted()
        if (!waiting || Date.now() >= deadline) {
          throw new ActionRefused(
            `Could not confirm the request was still active, so ${what} was not clicked.`,
          )
        }
        assertClickable()
        limits.page().resolve(target, 'click')
        const hit = hitAt(element, spot, 'click')
        if (hit !== 'target') throw new ActionRefused(covered[hit])
        limits.page().click(() => {
          const destination = link == null ? null : link.pathname + link.search + link.hash
          if (link == null) press(element, spot)
          else pressDashboardLink(element, spot, link, router)
          limits.pressed(what)
          const opened = router.history.location.href
          if (opened !== from.href && destination != null && opened !== destination)
            throw new PageChanged()
        })
        const opened = router.history.location.pathname
        await pageSettlesAfterClick(router, limits)
        return { what, opened: opened === from.pathname ? null : opened }
      } finally {
        releaseCursor()
        if (chat.minimized) chatWindow.expand()
      }
    },
    point: async (target, note, limits) => {
      const element = limits.page().resolve(target, 'point')
      const chat = { minimized: false }
      try {
        const spot = await exposedSpot(
          element,
          'point',
          limits.signal,
          () => (chat.minimized = chatWindow.minimize()),
        )
        await pointWithCursor(spot, limits.signal)
        if (!(await limits.stillWaiting())) {
          throw new ActionRefused(
            'Could not confirm the request was still active, so nothing was highlighted.',
          )
        }
        const visible = pointerTransparent(element)
          ? await visibleBox(element, limits.signal)
          : undefined
        limits.page().resolve(target, 'point')
        const hit = hitAt(element, spot, 'point', visible)
        if (hit !== 'target') throw new ActionRefused(covered[hit])
        limits.page()
        around.point({ element, note })
        chat.minimized = false
        return describeOnPage(element)
      } finally {
        releaseCursor()
        if (chat.minimized) chatWindow.expand()
      }
    },
    scroll: async (target, direction, limits) => {
      const item = limits.page().resolve(target, 'point')
      let area = item.matches(landmark) ? item : item.parentElement
      while (area && !canScroll(area, direction)) area = area.parentElement
      if (area == null) throw new ActionRefused(`The page can’t scroll ${direction} from there.`)
      const distance = area.clientHeight * 0.8
      area.scrollBy({ top: direction === 'up' ? -distance : distance, behavior: 'instant' })
      await wait(scrollSettlesMs, limits.signal)
    },
  }
}

const leftToItsTimeout = () => undefined

export function useAssistantPage(getContext: (snapshot: () => string) => string) {
  const router = useRouter()
  const generation = useRef(0)
  const inputs = useMemo(() => new Map<string, CapturedPage>(), [])
  useLayoutEffect(
    () =>
      router.history.subscribe(() => {
        generation.current++
      }),
    [router],
  )
  return {
    inputs,
    context: (idempotencyKey: string) => {
      const location = () => JSON.stringify([generation.current, router.history.location.href])
      return getContext(() => {
        const page = capturePage(location)
        inputs.set(idempotencyKey, page)
        return page.outline
      })
    },
  }
}

export function usePageActions(
  scope: AgentChatScope,
  chat: Pick<
    UseAgentChatResult,
    | 'events'
    | 'hasOlderMessages'
    | 'isLoadingOlderMessages'
    | 'loadOlderMessages'
    | 'subscribeToolCallUpdates'
  >,
  viewerActorID: string | undefined,
  { inputs }: ReturnType<typeof useAssistantPage>,
  canOperate: boolean,
  chatWindow: ChatWindow,
) {
  const client = useOmnaraClient()
  const router = useRouter()
  const { orgID, projectID, agentID } = scope
  const whose = useEffectEvent<Surroundings['whose']>((call) =>
    whoseCall(chat.events, call, viewerActorID, inputs, chat.hasOlderMessages),
  )
  const loadEarlierConversation = useEffectEvent(() => {
    if (!chat.isLoadingOlderMessages) chat.loadOlderMessages()
  })
  const minimize = useEffectEvent(chatWindow.minimize)
  const expand = useEffectEvent(chatWindow.expand)
  const [pointer, setPointer] = useState<PagePointer | null>(null)

  const { events, subscribeToolCallUpdates } = chat
  const seen = useRef(new Set<string>())
  useLayoutEffect(() => {
    if (inputs.size !== 0) releasePreviousPages(inputs, events)
    if (seen.current.size === 0) return
    for (const event of events) {
      if (event.event_kind === 'tool_result') seen.current.delete(event.tool_call_id)
    }
  }, [events, inputs])
  useLayoutEffect(() => {
    if (!canOperate) return
    let visible = new AbortController()
    function syncVisibility() {
      if (document.visibilityState !== 'visible') visible.abort()
      else if (visible.signal.aborted) visible = new AbortController()
    }
    syncVisibility()
    document.addEventListener('visibilitychange', syncVisibility)
    const page = createPageTools(
      pageActionHost({
        router,
        chatWindow: { minimize, expand },
        whose,
        loadEarlierConversation,
        point: setPointer,
        read: async (call, signal) => {
          const { data } = await sdk.getToolCall({
            client,
            path: { orgID, projectID, agentID: call.agentID, toolCallID: call.toolCallID },
            signal,
          })
          return { ready: data.state === 'ready', leftMs: data.expires_in_ms }
        },
      }),
    )
    const worker = createCustomToolWorker({ client, path: { orgID, projectID }, tools: page.tools })
    const unsubscribe = subscribeToolCallUpdates((update) => {
      if (
        update.org_id !== orgID ||
        update.project_id !== projectID ||
        update.agent_id !== agentID ||
        update.parent_tool_call_id != null
      )
        return
      if (update.state === 'completed') {
        seen.current.delete(update.tool_call_id)
        void worker.handle(update).catch(leftToItsTimeout)
        return
      }
      if (update.state !== 'ready' || !update.name || !Object.hasOwn(page.tools, update.name))
        return
      if (seen.current.has(update.tool_call_id)) return
      seen.current.add(update.tool_call_id)
      if (visible.signal.aborted || inputs.size === 0) return
      void page
        .inLine(update.tool_call_id, visible.signal, () => worker.handle(update))
        .catch(leftToItsTimeout)
    })
    return () => {
      unsubscribe()
      document.removeEventListener('visibilitychange', syncVisibility)
      visible.abort()
    }
  }, [agentID, canOperate, client, inputs, orgID, projectID, router, subscribeToolCallUpdates])

  return {
    pointer,
    onDismiss() {
      setPointer(null)
    },
  }
}
