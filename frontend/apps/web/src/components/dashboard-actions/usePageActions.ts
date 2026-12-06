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
  wait,
} from './assistant-cursor'
import {
  type ClickReceipts,
  clickTool,
  createPageTools,
  type PageActionHost,
  type PageActionLimits,
  type PageClick,
  type PagePointer,
  pointAtTool,
  whileLooking,
  whoseCall,
} from './page-actions'
import {
  clickBlocker,
  describeOnPage,
  matchClickableOnPage,
  matchOnPage,
  type PageMatch,
} from './page-snapshot'
import { type CapturedPage, capturePage, PageChanged, releaseFinishedPages } from './page-view'

const pollMs = 150
const targetAppearsMs = 1000
const clickTakesEffectMs = 250
const pageSettlesMs = 3500
const ownershipKnownMs = 3000

function whileInTime({ signal, deadline }: Pick<PageActionLimits, 'signal' | 'deadline'>) {
  const controller = new AbortController()
  const stop = () => {
    controller.abort()
  }
  signal.addEventListener('abort', stop, { once: true })
  if (signal.aborted) stop()
  const timer = Number.isFinite(deadline)
    ? setTimeout(stop, Math.max(deadline - Date.now(), 0))
    : undefined
  return {
    signal: controller.signal,
    release: () => {
      clearTimeout(timer)
      signal.removeEventListener('abort', stop)
    },
  }
}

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

function pressDashboardLink(element: Element, link: HTMLAnchorElement, router: PageRouter) {
  const href = link.href
  function navigate(event: MouseEvent) {
    if (event.target !== element || event.defaultPrevented) return
    event.preventDefault()
    if (link.href === href) router.history.push(link.pathname + link.search + link.hash)
  }
  window.addEventListener('click', navigate)
  try {
    press(element)
  } finally {
    window.removeEventListener('click', navigate)
  }
}

export interface Surroundings {
  router: PageRouter | undefined
  looking: () => AbortSignal
  whose: (call: { turnID: string; toolCallID: string }) => ReturnType<typeof whoseCall>
  page: PageActionHost['page']
  loadEarlierConversation: () => void
  read: (
    call: Parameters<PageActionHost['read']>[0],
    signal: AbortSignal,
  ) => ReturnType<PageActionHost['read']>
  point: (pointer: PagePointer) => void
  follow: () => void
}

export function pageActionHost(around: Surroundings): PageActionHost {
  const { router, follow } = around
  return {
    looking: around.looking,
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
    read: async (call, limits) => {
      const inTime = whileInTime(limits)
      try {
        return await around.read(call, inTime.signal)
      } finally {
        inTime.release()
      }
    },
    find: async (target, how, limits) => {
      const { signal, deadline } = limits
      const match = how === 'click' ? matchClickableOnPage : matchOnPage
      const wait = Math.min(
        targetAppearsMs,
        deadline - Date.now() - (how === 'click' ? cursorClickMs : 0),
      )
      const found = await until<PageMatch>(
        () => {
          limits.page()
          const current = match(target)
          return current.kind === 'none' ? null : current
        },
        wait,
        signal,
      )
      return found ?? { kind: 'none' }
    },
    click: async (element, limits) => {
      const { signal, deadline, stillWaiting } = limits
      limits.page().checkTarget(element)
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
      const from = router.history.location
      try {
        await approachWithCursor(element, signal)
        const [waiting] = await Promise.all([stillWaiting(), pressWithCursor(signal)])
        signal.throwIfAborted()
        if (!waiting || Date.now() >= deadline) {
          const why = `Omnara had stopped waiting before ${what} could be clicked, so it was not clicked.`
          return { outcome: 'refused', why }
        }
        const blockedAfterTravel = blocked()
        if (blockedAfterTravel != null) return blockedAfterTravel
        const page = limits.page()
        page.checkTarget(element)
        page.click(() => {
          const destination = link == null ? null : link.pathname + link.search + link.hash
          if (link == null) press(element)
          else pressDashboardLink(element, link, router)
          limits.pressed(what)
          const opened = router.history.location.href
          if (opened !== from.href && destination != null && opened !== destination)
            throw new PageChanged()
        })
        await pageSettlesAfterClick(router, limits)
      } finally {
        releaseCursor()
      }
      const opened = router.history.location.pathname
      if (opened !== from.pathname) follow()
      return { outcome: 'clicked', what, opened: opened === from.pathname ? null : opened }
    },
    point: async (pointer, limits) => {
      limits.page().checkTarget(pointer.element)
      try {
        await pointWithCursor(pointer.element, limits.signal)
        limits.page().checkTarget(pointer.element)
        around.point(pointer)
      } finally {
        releaseCursor()
      }
    },
    describe: describeOnPage,
  }
}

const leftToItsTimeout = () => undefined

export function useAssistantPage(getContext: (snapshot: () => string) => string) {
  const router = useRouter()
  const generation = useRef(0)
  const inputs = useMemo(() => new Map<string, CapturedPage>(), [])
  const clicks = useMemo<ClickReceipts>(() => new Map(), [])
  useLayoutEffect(
    () =>
      router.history.subscribe(() => {
        generation.current++
      }),
    [router],
  )
  return {
    inputs,
    clicks,
    context: (idempotencyKey: string) => {
      const location = () => JSON.stringify([generation.current, router.history.location.href])
      const context = getContext(() => {
        const page = capturePage(location)
        inputs.set(idempotencyKey, page)
        return page.outline
      })
      if (!context) return context
      const paths = new Set(
        Object.values(router.routesById)
          .filter((route) => route.id.includes('/onboarded/') || route.fullPath === '/user/account')
          .map((route) => route.fullPath),
      )
      return `${context}\n\nDashboard routes (substitute resource IDs for parameters):\n${[...paths].join(' ')}`
    },
  }
}

export function usePageActions(
  scope: { orgID: string; projectID: string; agentID: string },
  chat: Pick<
    UseAgentChatResult,
    | 'events'
    | 'isWorking'
    | 'hasOlderMessages'
    | 'isLoadingOlderMessages'
    | 'loadOlderMessages'
    | 'sentInput'
    | 'subscribeToolCallUpdates'
  >,
  viewerActorID: string | undefined,
  { inputs, clicks }: ReturnType<typeof useAssistantPage>,
  enabled: boolean,
  surface: Pick<Surroundings, 'point' | 'follow'>,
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
  const point = useEffectEvent(surface.point)
  const follow = useEffectEvent(surface.follow)

  const { events, isWorking, subscribeToolCallUpdates } = chat
  useLayoutEffect(() => {
    releaseFinishedPages(inputs, events, isWorking)
  }, [events, inputs, isWorking])
  useLayoutEffect(() => {
    if (!enabled) return
    const looking = whileLooking()
    const page = createPageTools(
      pageActionHost({
        router,
        looking: looking.signal,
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
        follow: () => {
          follow()
        },
      }),
      clicks,
    )
    const worker = createCustomToolWorker({ client, path: { orgID, projectID }, tools: page.tools })
    const unsubscribe = subscribeToolCallUpdates((update) => {
      if (
        update.org_id !== orgID ||
        update.project_id !== projectID ||
        update.agent_id !== agentID ||
        update.parent_tool_call_id != null ||
        (update.state === 'ready' && update.name !== clickTool && update.name !== pointAtTool)
      )
        return
      if (update.state === 'completed') page.completed(update.tool_call_id)
      const handled =
        update.state === 'ready'
          ? page.inLine(update.tool_call_id, () => worker.handle(update))
          : worker.handle(update)
      void handled.catch(leftToItsTimeout)
    })
    return () => {
      unsubscribe()
      looking.stop()
    }
  }, [agentID, clicks, client, enabled, inputs, orgID, projectID, router, subscribeToolCallUpdates])
}
