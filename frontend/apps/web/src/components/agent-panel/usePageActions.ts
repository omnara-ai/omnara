import { type UseAgentChatResult, useOmnaraClient } from '@omnara/react'
import { createCustomToolWorker, sdk } from '@omnara/sdk'
import { useRouter } from '@tanstack/react-router'
import { useContext, useEffect, useEffectEvent } from 'react'

import { isDashboardPage, type PageRouter } from '@/lib/dashboard-page'

import { AssistantContext } from './assistant-context'
import {
  approachWithCursor,
  cursorClickMs,
  pointWithCursor,
  press,
  pressWithCursor,
  releaseCursor,
} from './assistant-cursor'
import {
  createPageTools,
  type PageActionHost,
  type PageActionLimits,
  type PageClick,
  type PagePointer,
  whileLooking,
  whoseCall,
} from './page-actions'
import {
  clickBlocker,
  describeOnPage,
  matchClickableOnPage,
  matchOnPage,
  type PageMatch,
  pageSnapshot,
} from './page-snapshot'

const pollMs = 150
// How long a target gets to appear before the answer says it is not there.
const findMs = 1000
// A menu or dialog takes a moment to appear after the press.
const reactMs = 250
// The longest a click waits for the page it opened to finish loading.
const settleMs = 3500
// The longest a call waits for the conversation to show whose it is.
const evidenceMs = 3000

/** Aborts with the call, and when its time runs out. Returns the signal and how to let go of it. */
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
  signal?: AbortSignal,
): Promise<T | null> {
  const deadline = Date.now() + timeoutMs
  for (;;) {
    signal?.throwIfAborted()
    const value = read()
    if (value != null || Date.now() >= deadline) return value
    await new Promise((resolve) => setTimeout(resolve, pollMs))
  }
}

function pageSettled(router: PageRouter, pathname: string | null): boolean {
  if (router.state.isLoading) return false
  if (pathname != null && window.location.pathname !== pathname) return false
  const loading = document.querySelectorAll('main [data-slot="skeleton"], main .state-loading')
  return ![...loading].some(
    (element) => element.closest('[data-assistant-surface]') == null && element.checkVisibility(),
  )
}

/** What carrying out a page action needs from the dashboard around it. */
export interface Surroundings {
  router: PageRouter | undefined
  /**
   * The signal for work that starts now. It aborts when the user stops looking: the
   * conversation leaves the screen or the tab is hidden.
   */
  looking: () => AbortSignal
  whose: (call: { turnID: string; toolCallID: string }) => ReturnType<typeof whoseCall>
  /** Loads the conversation from before what is on hand, unless that is already under way. */
  loadEarlier: () => void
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
    ours: async (call, { signal, deadline }) => {
      const whose = await until(
        () => {
          const known = around.whose(call)
          if (known === 'unloaded') around.loadEarlier()
          return known === 'ours' || known === 'another' ? known : null
        },
        Math.min(evidenceMs, deadline - Date.now()),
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
    find: async (target, how, { signal, deadline }) => {
      const match = how === 'click' ? matchClickableOnPage : matchOnPage
      const wait = Math.min(findMs, deadline - Date.now() - (how === 'click' ? cursorClickMs : 0))
      const found = await until<PageMatch>(
        () => {
          const current = match(target)
          return current.kind === 'none' ? null : current
        },
        wait,
        signal,
      )
      return found ?? { kind: 'none' }
    },
    click: async (element, { signal, deadline, stillWaiting }) => {
      const what = describeOnPage(element)
      if (router == null) return { outcome: 'refused', why: 'Nothing can be clicked here.' }
      const blocked = (): PageClick | null => {
        const blocker = clickBlocker(element)
        if (blocker === 'disabled') {
          return { outcome: 'refused', why: `${what} is disabled, so nothing was clicked.` }
        }
        if (blocker === 'gone') {
          const why = `${what} was no longer on the user's screen when the cursor reached it, so nothing was clicked.`
          return { outcome: 'refused', why }
        }
        return null
      }
      const blockedAtFirst = blocked()
      if (blockedAtFirst != null) return blockedAtFirst
      const link = element instanceof HTMLAnchorElement ? element : null
      const leaves =
        link != null &&
        (link.origin !== window.location.origin || !isDashboardPage(router, link.pathname))
      if (leaves) {
        const why = `${what} leaves the dashboard, so it was not clicked. Give the user the link instead.`
        return { outcome: 'refused', why }
      }
      if (deadline - Date.now() < cursorClickMs + reactMs) {
        const why = `There was no time left to click ${what}, so it was not clicked. Ask for it again.`
        return { outcome: 'refused', why }
      }
      const from = window.location.pathname
      try {
        await approachWithCursor(element, signal)
        // Omnara is asked while the cursor presses: as late as possible, and at no cost in
        // time. Either step throws if the call is called off, so nothing below follows one.
        const [waiting] = await Promise.all([stillWaiting(), pressWithCursor(signal)])
        signal.throwIfAborted()
        if (!waiting || Date.now() >= deadline) {
          const why = `Omnara had stopped waiting before ${what} could be clicked, so it was not clicked.`
          return { outcome: 'refused', why }
        }
        // The page had the whole of the cursor's travel to change under it.
        const blockedNow = blocked()
        if (blockedNow != null) return blockedNow
        if (link == null) {
          press(element)
        } else {
          if (link.pathname !== from) follow()
          router.history.push(`${link.pathname}${link.search}${link.hash}`)
        }
        // From here the click has happened and is reported whatever follows, so nothing
        // calls these waits off.
        await new Promise((resolve) => setTimeout(resolve, reactMs))
        const destination = link?.pathname ?? null
        await until(
          () => (pageSettled(router, destination) ? true : null),
          Math.min(settleMs, deadline - Date.now()),
        )
      } finally {
        releaseCursor()
      }
      const opened = window.location.pathname
      if (link == null && opened !== from) follow()
      return { outcome: 'clicked', what, opened: opened === from ? null : opened }
    },
    point: async (pointer) => {
      try {
        await pointWithCursor(pointer.element, around.looking())
      } catch {
        return
      }
      around.point(pointer)
      releaseCursor()
    },
    describe: describeOnPage,
    snapshot: pageSnapshot,
  }
}

interface Viewer {
  /** The assistant is the viewer's own. No other agent is given their dashboard. */
  enabled: boolean
  actorId: string | undefined
}

/**
 * Carries out the assistant's page tool calls in this browser, with its cursor: clicking
 * something and reporting what the screen shows afterwards, or pointing at something and
 * reporting whether it was there. A call is taken up when the live conversation says it
 * became ready, so nothing from before this conversation was on screen ever runs. Calls take
 * turns in the order they were announced. Until something is clicked, a call stops when
 * Omnara stops waiting for it or the user stops looking: the conversation leaves the screen,
 * or the tab is hidden. Once something is clicked, that is reported.
 */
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
  viewer: Viewer,
) {
  const client = useOmnaraClient()
  // SAFETY: without a RouterProvider (tests, embeds) the hook returns undefined at runtime,
  // which its declared type omits.
  const router = useRouter({ warn: false }) as PageRouter | undefined
  const surface = useContext(AssistantContext)
  const { orgID, projectID, agentID } = scope
  const whoseNow = useEffectEvent((call: { turnID: string; toolCallID: string }) =>
    whoseCall(
      chat.events,
      call,
      { actorID: viewer.actorId, sent: chat.sentInput },
      chat.hasOlderMessages,
    ),
  )
  const loadEarlier = useEffectEvent(() => {
    if (!chat.isLoadingOlderMessages) chat.loadOlderMessages()
  })
  const point = useEffectEvent(surface.point)
  const follow = useEffectEvent(surface.follow)

  const { enabled } = viewer
  const { subscribeToolCallUpdates } = chat
  useEffect(() => {
    const looking = whileLooking()
    const page = createPageTools(
      pageActionHost({
        router,
        looking: looking.signal,
        whose: (call) => whoseNow(call),
        loadEarlier: () => {
          loadEarlier()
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
    )
    const worker = createCustomToolWorker({ client, path: { orgID, projectID }, tools: page.tools })
    const unsubscribe = subscribeToolCallUpdates((update) => {
      if (!enabled || update.agent_id !== agentID) return
      const handled =
        update.state === 'ready'
          ? page.inLine(update.tool_call_id, () => worker.handle(update))
          : worker.handle(update)
      // A call that is called off, or whose answer cannot be delivered, runs into its timeout.
      void handled.catch(() => undefined)
    })
    return () => {
      unsubscribe()
      looking.stop()
    }
  }, [agentID, client, enabled, orgID, projectID, router, subscribeToolCallUpdates])
}
