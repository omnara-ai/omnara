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

export function whoseCall(
  events: AgentEvent[],
  call: { turnID: string; toolCallID: string },
  asker: Asker,
  olderEventsExist: boolean,
): 'ours' | 'another' | 'unknown' | 'unloaded' {
  if (asker.actorID == null) return 'unknown'
  const first = events.findIndex((event) => event.turn_id === call.turnID)
  if (first === -1) return 'unknown'
  if (first === 0 && olderEventsExist) return 'unloaded'
  const turn = events.filter((event) => event.turn_id === call.turnID)
  const made = turn.find(
    (event) =>
      event.event_kind === 'model_output' &&
      event.content_blocks.some(
        (block) => block.type === 'tool_call' && block.tool_call_id === call.toolCallID,
      ),
  )
  if (made == null) return 'unknown'
  const said = turn.filter(saidByAPerson)
  if (said.some((input) => input.actor_id !== asker.actorID)) return 'another'
  const answering = said
    .filter((input) => input.input_kind === 'content' && input.sequence < made.sequence)
    .at(-1)
  return answering != null && asker.sent(answering.input_idempotency_key) ? 'ours' : 'another'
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
  point: (pointer: PagePointer) => Promise<void>
  describe: (element: Element) => string
  snapshot: () => string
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

interface Carried {
  result: SubmitToolCallResultRequest
  cursorBusyAfterAnswer?: Promise<void>
}

interface PlaceInLine {
  reached: Promise<void>
  looking: AbortSignal
  takenByHandler: boolean
  leave: (cursorBusy?: Promise<void>) => void
}

export function createPageTools(host: PageActionHost) {
  const seen = () => `What the user sees now:\n${host.snapshot()}`

  let endOfLine: Promise<void> = Promise.resolve()
  const places = new Map<string, PlaceInLine>()

  async function inLine<T>(toolCallID: string, handle: () => Promise<T>): Promise<T | undefined> {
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

  async function click(call: CustomToolCall, limits: PageActionLimits): Promise<Carried> {
    const input = clickInput.safeParse(call.input)
    if (!input.success) return { result: answer('failed', 'Say what to click.') }
    const { target } = input.data
    const match = await host.find(target, 'click', limits)
    if (match.kind !== 'one') {
      return { result: answer('failed', `${unresolved(match, target)}\n\n${seen()}`) }
    }
    const done = await host.click(match.element, limits)
    if (done.outcome === 'refused') {
      return { result: answer('failed', `${done.why}\n\n${seen()}`) }
    }
    const opened = done.opened == null ? '' : ` It opened ${done.opened}.`
    return { result: answer('succeeded', `Clicked ${done.what}.${opened}\n\n${seen()}`) }
  }

  async function pointAt(call: CustomToolCall, limits: PageActionLimits): Promise<Carried> {
    const input = pointInput.safeParse(call.input)
    if (!input.success) return { result: answer('failed', 'Say what to point at.') }
    const { target, note } = input.data
    const match = await host.find(target, 'point', limits)
    if (match.kind !== 'one') {
      return { result: answer('failed', `${unresolved(match, target)}\n\n${seen()}`) }
    }
    const what = host.describe(match.element)
    return {
      result: answer('succeeded', `Pointed at ${what}. The user can see it marked.`),
      cursorBusyAfterAnswer: host.point({ element: match.element, note }),
    }
  }

  const tool =
    (
      carryOut: (call: CustomToolCall, limits: PageActionLimits) => Promise<Carried>,
    ): CustomToolHandler =>
    async (call): Promise<CustomToolHandlerResult> => {
      const place = places.get(call.toolCallID)
      if (place == null) throw new Error(`Page call ${call.toolCallID} was not announced.`)
      place.takenByHandler = true
      await place.reached
      const within = {
        signal: AbortSignal.any([call.signal, place.looking]),
        deadline: call.answerBy == null ? Infinity : call.answerBy.getTime() - answerDeliveryMs,
      }
      const limits: PageActionLimits = {
        ...within,
        stillWaiting: async () => {
          const asked = Date.now()
          const now = await host.read(call, within).catch(() => null)
          if (now == null || !now.ready) return false
          return now.leftMs == null || asked + now.leftMs - answerDeliveryMs > Date.now()
        },
      }
      let cursorBusy: Promise<void> | undefined
      try {
        within.signal.throwIfAborted()
        if (!(await host.ours(call, within))) return { outcome: 'deferred' }
        const carried = await carryOut(call, limits)
        cursorBusy = carried.cursorBusyAfterAnswer
        return carried.result
      } catch (error) {
        const userStoppedLooking = within.signal.aborted && !call.signal.aborted
        if (userStoppedLooking) return { outcome: 'deferred' }
        throw error
      } finally {
        place.leave(cursorBusy)
      }
    }

  return {
    inLine,
    tools: {
      [clickTool]: tool(click),
      [pointAtTool]: tool(pointAt),
    } satisfies Record<string, CustomToolHandler>,
  }
}
