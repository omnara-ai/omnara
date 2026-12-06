import type {
  AgentEvent,
  CustomToolCall,
  CustomToolCallRef,
  CustomToolHandler,
  CustomToolHandlerResult,
  SubmitToolCallResultRequest,
} from '@omnara/sdk'
import * as z from 'zod'

import type { PageMatch } from './page-snapshot'
import { type CapturedPage, PageChanged, SnapshotChanged } from './page-view'

export const clickTool = 'dashboard_click'
export const pointAtTool = 'dashboard_point_at'

const clickInput = z.object({ target: z.string().min(1) })
const pointInput = z.object({ target: z.string().min(1), note: z.string().optional() })

const answerDeliveryMs = 500

export type PageClick =
  { outcome: 'clicked'; what: string; opened: string | null } | { outcome: 'refused'; why: string }

export interface PagePointer {
  element: Element
  note: string | undefined
}

export interface PageActionLimits {
  signal: AbortSignal
  deadline: number
  page: () => CapturedPage
  pressed: (what: string) => void
  stillWaiting: () => Promise<boolean>
}

export interface Asker {
  actorID: string | undefined
  sent: (idempotencyKey: string | undefined) => boolean
}

type PersonInput = Extract<AgentEvent, { event_kind: 'agent_input' }>

function saidByAPerson(event: AgentEvent): event is PersonInput {
  return event.event_kind === 'agent_input' && event.input_kind !== 'config_change'
}

function localInput(turn: AgentEvent[], asker: Asker) {
  const inputs = turn.filter(saidByAPerson)
  if (asker.actorID == null || inputs.some((input) => input.actor_id !== asker.actorID))
    return undefined
  const last = inputs.at(-1)
  return last?.input_kind === 'content' && asker.sent(last.input_idempotency_key) ? last : undefined
}

type CallOwner = { kind: 'ours'; key: string } | { kind: 'another' | 'unknown' | 'unloaded' }

export function whoseCall(
  events: AgentEvent[],
  call: { turnID: string; toolCallID: string },
  asker: Asker,
  olderEventsExist: boolean,
): CallOwner {
  if (asker.actorID == null) return { kind: 'unknown' }
  const turn = events.filter((event) => event.turn_id === call.turnID)
  const first = turn[0]
  if (first == null) return { kind: 'unknown' }
  if (olderEventsExist && (first === events[0] || !first.is_opening_event))
    return { kind: 'unloaded' }
  const made = turn.find(
    (event) =>
      event.event_kind === 'model_output' &&
      event.content_blocks.some(
        (block) => block.type === 'tool_call' && block.tool_call_id === call.toolCallID,
      ),
  )
  if (made == null) return { kind: 'unknown' }
  const answering = localInput(turn, asker)
  return answering?.input_idempotency_key != null && answering.sequence < made.sequence
    ? { kind: 'ours', key: answering.input_idempotency_key }
    : { kind: 'another' }
}

export function whileLooking() {
  let looking = new AbortController()
  const follow = () => {
    if (document.visibilityState !== 'visible') looking.abort()
    else if (looking.signal.aborted) looking = new AbortController()
  }
  follow()
  document.addEventListener('visibilitychange', follow)
  return {
    signal: () => looking.signal,
    stop: () => {
      document.removeEventListener('visibilitychange', follow)
      looking.abort()
    },
  }
}

export function pageActionVisibility() {
  let looking: ReturnType<typeof whileLooking> | undefined
  const inputs = new WeakMap<CapturedPage, AbortSignal>()
  const calls = new Map<string, AbortSignal>()
  return {
    watch() {
      looking = whileLooking()
      return looking.stop
    },
    signal() {
      return looking?.signal() ?? AbortSignal.abort()
    },
    capture(page: CapturedPage) {
      if (looking) inputs.set(page, looking.signal())
    },
    canRecover(page: CapturedPage) {
      return inputs.get(page)?.aborted === false
    },
    accept(id: string) {
      const signal = calls.get(id) ?? looking?.signal()
      if (!signal) return false
      calls.set(id, signal)
      return !signal.aborted
    },
    completed(id: string) {
      calls.delete(id)
    },
  }
}

export interface PageActionHost {
  looking: () => AbortSignal
  ours: (
    call: { turnID: string; toolCallID: string },
    limits: Pick<PageActionLimits, 'signal' | 'deadline'>,
  ) => Promise<boolean>
  read: (
    call: CustomToolCallRef,
    limits: Pick<PageActionLimits, 'signal' | 'deadline'>,
  ) => Promise<{ ready: boolean; leftMs: number | undefined }>
  find: (target: string, how: 'click' | 'point', limits: PageActionLimits) => Promise<PageMatch>
  click: (element: Element, limits: PageActionLimits) => Promise<PageClick>
  point: (pointer: PagePointer, limits: PageActionLimits) => Promise<void>
  describe: (element: Element) => string
  page: (call: CustomToolCall) => CapturedPage
}

function answer(outcome: 'succeeded' | 'failed', text: string): SubmitToolCallResultRequest {
  return { outcome, content_blocks: [{ type: 'text', text }] }
}

function unresolved(match: Exclude<PageMatch, { kind: 'one' }>, target: string): string {
  const named = JSON.stringify(target)
  if (match.kind === 'several') {
    return `${String(match.refs.length)} different things on the user's screen match ${named}: ${match.refs.join(', ')}. Give the ref of the one you mean; the outline below shows where each one is.`
  }
  if (match.kind === 'gone') return `${named} is no longer on the user's screen.`
  return `Nothing matching ${named} is on the user's screen.`
}

interface PlaceInLine {
  reached: Promise<void>
  looking: AbortSignal
  takenByHandler: boolean
  leave: () => void
}

export type ClickReceipts = Map<string, { what: string; expiresAt: number }>

export function createPageTools(host: PageActionHost, clicks: ClickReceipts) {
  const seen = (limits: PageActionLimits, resetRefs = false) =>
    `What the user sees now:\n${limits.page().refresh(resetRefs)}`

  let endOfLine: Promise<void> = Promise.resolve()
  const places = new Map<string, PlaceInLine>()

  async function inLine<T>(toolCallID: string, handle: () => Promise<T>): Promise<T | undefined> {
    for (const [id, click] of clicks) {
      if (click.expiresAt <= Date.now()) clicks.delete(id)
    }
    if (places.has(toolCallID)) return undefined
    let leave: PlaceInLine['leave'] = () => undefined
    const left = new Promise<void>((resolve) => {
      leave = resolve
    })
    const place: PlaceInLine = {
      reached: endOfLine,
      looking: host.looking(),
      takenByHandler: false,
      leave,
    }
    endOfLine = place.reached.then(() => left).catch(() => undefined)
    places.set(toolCallID, place)
    try {
      return await handle()
    } finally {
      places.delete(toolCallID)
      if (!place.takenByHandler) place.leave()
    }
  }

  async function click(
    call: CustomToolCall,
    limits: PageActionLimits,
  ): Promise<SubmitToolCallResultRequest> {
    const input = clickInput.safeParse(call.input)
    if (!input.success) return answer('failed', 'Say what to click.')
    const { target } = input.data
    const match = await host.find(target, 'click', limits)
    if (match.kind !== 'one') {
      return answer('failed', `${unresolved(match, target)}\n\n${seen(limits)}`)
    }
    const done = await host.click(match.element, limits)
    if (done.outcome === 'refused') {
      return answer('failed', `${done.why}\n\n${seen(limits)}`)
    }
    const opened = done.opened == null ? '' : ` It opened ${done.opened}.`
    return answer('succeeded', `Clicked ${done.what}.${opened}\n\n${seen(limits)}`)
  }

  async function pointAt(
    call: CustomToolCall,
    limits: PageActionLimits,
  ): Promise<SubmitToolCallResultRequest> {
    const input = pointInput.safeParse(call.input)
    if (!input.success) return answer('failed', 'Say what to point at.')
    const { target, note } = input.data
    const match = await host.find(target, 'point', limits)
    if (match.kind !== 'one') {
      return answer('failed', `${unresolved(match, target)}\n\n${seen(limits)}`)
    }
    const what = host.describe(match.element)
    await host.point({ element: match.element, note }, limits)
    return answer('succeeded', `Pointed at ${what}. The user can see it marked.`)
  }

  const tool =
    (
      carryOut: (
        call: CustomToolCall,
        limits: PageActionLimits,
      ) => Promise<SubmitToolCallResultRequest>,
    ): CustomToolHandler =>
    async (call): Promise<CustomToolHandlerResult> => {
      const place = places.get(call.toolCallID)
      if (place == null) throw new Error(`Page call ${call.toolCallID} was not announced.`)
      place.takenByHandler = true
      await place.reached
      const deadline = call.answerBy == null ? Infinity : call.answerBy.getTime() - answerDeliveryMs
      const expired = new AbortController()
      const expire = () => {
        expired.abort()
      }
      const timer = Number.isFinite(deadline)
        ? setTimeout(expire, Math.max(0, deadline - Date.now()))
        : undefined
      const within = {
        signal: AbortSignal.any([call.signal, place.looking, expired.signal]),
        deadline,
      }
      const limits: PageActionLimits = {
        ...within,
        page: () => {
          if (Date.now() >= deadline) expire()
          within.signal.throwIfAborted()
          const page = host.page(call)
          page.checkRoute()
          return page
        },
        pressed: (what) => {
          clicks.set(call.toolCallID, { what, expiresAt: call.answerBy?.getTime() ?? Infinity })
        },
        stillWaiting: async () => {
          const asked = Date.now()
          const now = await host.read(call, within).catch(() => null)
          if (now == null || !now.ready) return false
          return now.leftMs == null || asked + now.leftMs - answerDeliveryMs > Date.now()
        },
      }
      const receipt = (what: string) =>
        answer(
          'succeeded',
          `Clicked ${what}. The outcome is unverified. Ask the user to check it and send a new message from the page where they want to continue.`,
        )
      const execute = async (): Promise<CustomToolHandlerResult> => {
        const previous = clicks.get(call.toolCallID)
        if (previous != null) return receipt(previous.what)
        try {
          within.signal.throwIfAborted()
          if (!(await host.ours(call, within))) return { outcome: 'deferred' }
          limits.page()
          let result
          try {
            result = await carryOut(call, limits)
          } catch (error) {
            if (!(error instanceof SnapshotChanged)) throw error
            result = answer(
              'failed',
              `The page has changed. Choose a target from this updated outline.\n\n${seen(limits, true)}`,
            )
          }
          limits.page()
          return result
        } catch (error) {
          const click = clicks.get(call.toolCallID)
          if (click != null) return receipt(click.what)
          if (within.signal.aborted && !call.signal.aborted) return { outcome: 'deferred' }
          if (error instanceof PageChanged) {
            return answer(
              'failed',
              'The page changed since the assistant saw it. Ask the user for a fresh message on this page.',
            )
          }
          throw error
        }
      }
      try {
        const result = await execute()
        call.signal.throwIfAborted()
        return call.answerBy != null && Date.now() >= call.answerBy.getTime()
          ? { outcome: 'deferred' }
          : result
      } finally {
        clearTimeout(timer)
        place.leave()
      }
    }

  return {
    inLine,
    completed: (toolCallID: string) => {
      clicks.delete(toolCallID)
    },
    tools: {
      [clickTool]: tool(click),
      [pointAtTool]: tool(pointAt),
    } satisfies Record<string, CustomToolHandler>,
  }
}
