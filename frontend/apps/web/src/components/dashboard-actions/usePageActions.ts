import { type UseAgentChatResult, useOmnaraClient } from '@omnara/react'
import { createCustomToolWorker, sdk } from '@omnara/sdk'
import { useRouter } from '@tanstack/react-router'
import { useEffectEvent, useLayoutEffect, useMemo, useRef } from 'react'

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
  clickTool,
  createPageTools,
  type PageActionHost,
  type PageActionLimits,
  type PageClick,
  type PagePointer,
  pointAtTool,
  whoseCall,
} from './page-actions'
import { clickBlocker, describeOnPage, hitBelongsToControl } from './page-snapshot'
import {
  type CapturedPage,
  capturePage,
  PageChanged,
  releasePreviousPages,
  SnapshotChanged,
} from './page-view'

const pollMs = 150
const clickTakesEffectMs = 250
const pageSettlesMs = 3500
const ownershipKnownMs = 3000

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

export interface Surroundings {
  router: PageRouter | undefined
  whose: (call: { turnID: string; toolCallID: string }) => ReturnType<typeof whoseCall>
  page: PageActionHost['page']
  loadEarlierConversation: () => void
  read: (
    call: Parameters<PageActionHost['read']>[0],
    signal: AbortSignal,
  ) => ReturnType<PageActionHost['read']>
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
  if (underAssistant) throw new SnapshotChanged(covered.assistant)
  if (block === 'nearest') return exposedSpot(element, how, signal, 'center')
  throw new SnapshotChanged(covered.other)
}

export function pageActionHost(around: Surroundings): PageActionHost {
  const { router } = around
  return {
    page: around.page,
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
    read: (call, { signal }) => around.read(call, signal),
    click: async (target, limits) => {
      const { signal, deadline, stillWaiting } = limits
      const element = limits.page().resolve(target, 'click')
      const what = describeOnPage(element)
      if (router == null) return { outcome: 'refused', why: 'Nothing can be clicked here.' }
      const link = element.closest<HTMLAnchorElement>('a[href]')
      const blocked = (): PageClick | null => {
        const blocker = clickBlocker(element)
        if (blocker === 'disabled') {
          return { outcome: 'refused', why: `${what} is disabled, so nothing was clicked.` }
        }
        if (blocker === 'gone') {
          const why = `${what} was no longer on the user's screen when the cursor reached it, so nothing was clicked.`
          return { outcome: 'refused', why }
        }
        if (link != null) {
          if (link.origin !== window.location.origin || !isDashboardPage(router, link.pathname)) {
            return {
              outcome: 'refused',
              why: `${what} leaves the dashboard. Give the user the link instead.`,
            }
          }
          const target =
            link.getAttribute('target') ??
            document.querySelector<HTMLBaseElement>('base[target]')?.target
          if ((target && target.toLowerCase() !== '_self') || link.hasAttribute('download')) {
            return {
              outcome: 'refused',
              why: `${what} opens outside the current page. Ask the user to click it.`,
            }
          }
        }
        return null
      }
      const blockedBeforeTravel = blocked()
      if (blockedBeforeTravel != null) return blockedBeforeTravel
      if (deadline - Date.now() < cursorClickMs + clickTakesEffectMs) {
        const why = `There was no time left to click ${what}, so it was not clicked. Ask for it again.`
        return { outcome: 'refused', why }
      }
      const spot = await exposedSpot(element, 'click', signal)
      const from = router.history.location
      try {
        await approachWithCursor(spot, signal)
        const [waiting] = await Promise.all([stillWaiting(), pressWithCursor(signal)])
        signal.throwIfAborted()
        if (!waiting || Date.now() >= deadline) {
          const why = `Could not confirm the request was still active, so ${what} was not clicked.`
          return { outcome: 'refused', why }
        }
        const blockedAfterTravel = blocked()
        if (blockedAfterTravel != null) return blockedAfterTravel
        limits.page().resolve(target, 'click')
        const hit = hitAt(element, spot, 'click')
        if (hit !== 'target') throw new SnapshotChanged(covered[hit])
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
        return { outcome: 'clicked', what, opened: opened === from.pathname ? null : opened }
      } finally {
        releaseCursor()
      }
    },
    point: async (target, note, limits) => {
      const element = limits.page().resolve(target, 'point')
      const spot = await exposedSpot(element, 'point', limits.signal)
      try {
        await pointWithCursor(spot, limits.signal)
        if (!(await limits.stillWaiting())) {
          throw new SnapshotChanged(
            'Could not confirm the request was still active, so nothing was highlighted.',
          )
        }
        const visible = pointerTransparent(element)
          ? await visibleBox(element, limits.signal)
          : undefined
        limits.page().resolve(target, 'point')
        const hit = hitAt(element, spot, 'point', visible)
        if (hit !== 'target') throw new SnapshotChanged(covered[hit])
        limits.page()
        around.point({ element, note })
        return describeOnPage(element)
      } finally {
        releaseCursor()
      }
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
  scope: { orgID: string; projectID: string; agentID: string },
  chat: Pick<
    UseAgentChatResult,
    | 'events'
    | 'hasOlderMessages'
    | 'isLoadingOlderMessages'
    | 'loadOlderMessages'
    | 'sentInput'
    | 'subscribeToolCallUpdates'
  >,
  viewerActorID: string | undefined,
  { inputs }: ReturnType<typeof useAssistantPage>,
  enabled: boolean,
  onPoint: Surroundings['point'],
) {
  const client = useOmnaraClient()
  const router = useRouter()
  const { orgID, projectID, agentID } = scope
  const whoseNow = useEffectEvent((call: { turnID: string; toolCallID: string }) =>
    whoseCall(
      chat.events,
      call,
      { actorID: viewerActorID, sent: chat.sentInput },
      chat.hasOlderMessages,
    ),
  )
  const loadEarlierConversation = useEffectEvent(() => {
    if (!chat.isLoadingOlderMessages) chat.loadOlderMessages()
  })
  const point = useEffectEvent(onPoint)

  const { events, subscribeToolCallUpdates } = chat
  const seen = useRef(new Set<string>())
  useLayoutEffect(() => {
    releasePreviousPages(inputs, events)
    for (const event of events) {
      if (event.event_kind === 'tool_result') seen.current.delete(event.tool_call_id)
    }
  }, [events, inputs])
  useLayoutEffect(() => {
    if (!enabled) return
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
        whose: (call) => {
          const owner = whoseNow(call)
          return owner.kind === 'ours' && !inputs.has(owner.key) ? { kind: 'another' } : owner
        },
        page: (call) => {
          const owner = whoseNow(call)
          const page = owner.kind === 'ours' ? inputs.get(owner.key) : undefined
          if (page == null) throw new PageChanged()
          return page
        },
        loadEarlierConversation: () => {
          loadEarlierConversation()
        },
        read: async (call, signal) => {
          const { data } = await sdk.getToolCall({
            client,
            path: { orgID, projectID, agentID: call.agentID, toolCallID: call.toolCallID },
            signal,
          })
          return { ready: data.state === 'ready', leftMs: data.expires_in_ms }
        },
        point: (pointer) => {
          point(pointer)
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
      if (update.state !== 'ready' || (update.name !== clickTool && update.name !== pointAtTool))
        return
      if (seen.current.has(update.tool_call_id)) return
      seen.current.add(update.tool_call_id)
      if (visible.signal.aborted) return
      void page
        .inLine(update.tool_call_id, visible.signal, () => worker.handle(update))
        .catch(leftToItsTimeout)
    })
    return () => {
      unsubscribe()
      document.removeEventListener('visibilitychange', syncVisibility)
      visible.abort()
    }
  }, [agentID, client, enabled, inputs, orgID, projectID, router, subscribeToolCallUpdates])
}
