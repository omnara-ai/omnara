import type {
  AgentEvent,
  CustomToolCall,
  CustomToolCallRef,
  CustomToolHandler,
  CustomToolHandlerResult,
  SubmitToolCallResultRequest,
} from '@omnara/sdk'
import * as z from 'zod'

import {
  type CapturedPage,
  type PageActionReceipts,
  type PageActionReport,
  PageChanged,
  SnapshotChanged,
} from './page-view'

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
  pressed: (what: string, page: CapturedPage) => void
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
    signal(id?: string) {
      return (id == null ? looking?.signal() : calls.get(id)) ?? AbortSignal.abort()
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
  looking: (toolCallID: string) => AbortSignal
  ours: (
    call: { turnID: string; toolCallID: string },
    limits: Pick<PageActionLimits, 'signal' | 'deadline'>,
  ) => Promise<boolean>
  read: (
    call: CustomToolCallRef,
    limits: Pick<PageActionLimits, 'signal' | 'deadline'>,
  ) => Promise<{ ready: boolean; leftMs: number | undefined }>
  click: (target: string, limits: PageActionLimits) => Promise<PageClick>
  point: (target: string, note: string | undefined, limits: PageActionLimits) => Promise<string>
  page: (call: CustomToolCall) => CapturedPage
}

function answer(outcome: 'succeeded' | 'failed', text: string): SubmitToolCallResultRequest {
  return { outcome, content_blocks: [{ type: 'text', text }] }
}

interface PlaceInLine {
  reached: Promise<void>
  looking: AbortSignal
  takenByHandler: boolean
  leave: () => void
}

export function createPageTools(host: PageActionHost, receipts: PageActionReceipts) {
  function report(result: PageActionReport, page: CapturedPage, replay: boolean) {
    if (!result.includeOutline) return answer(result.outcome, result.text)
    const outline = replay
      ? `Latest page outline:\n${page.outline}`
      : `What the user sees now:\n${page.refresh()}`
    return answer(result.outcome, `${result.text}\n\n${outline}`)
  }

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
      looking: host.looking(toolCallID),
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

  async function click(call: CustomToolCall, limits: PageActionLimits): Promise<PageActionReport> {
    const input = clickInput.safeParse(call.input)
    if (!input.success)
      return { outcome: 'failed', text: 'Use the reference of a control from the latest outline.' }
    const done = await host.click(input.data.target, limits)
    if (done.outcome === 'refused')
      return { outcome: 'failed', text: done.why, includeOutline: true }
    const opened = done.opened == null ? '' : ` It opened ${done.opened}.`
    return { outcome: 'succeeded', text: `Clicked ${done.what}.${opened}`, includeOutline: true }
  }

  async function pointAt(
    call: CustomToolCall,
    limits: PageActionLimits,
  ): Promise<PageActionReport> {
    const input = pointInput.safeParse(call.input)
    if (!input.success)
      return { outcome: 'failed', text: 'Use a reference from the latest outline.' }
    const { target, note } = input.data
    const what = await host.point(target, note, limits)
    return { outcome: 'succeeded', text: `Pointed at ${what}.` }
  }

  const tool =
    (
      carryOut: (call: CustomToolCall, limits: PageActionLimits) => Promise<PageActionReport>,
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
      const previous = receipts.get(call.toolCallID)
      let pressed = previous?.pressed
      let ownerPage = previous?.page
      const limits: PageActionLimits = {
        ...within,
        page: () => {
          if (Date.now() >= deadline) expire()
          within.signal.throwIfAborted()
          const page = host.page(call)
          ownerPage ??= page
          if (page !== ownerPage) throw new PageChanged()
          page.checkRoute()
          return page
        },
        pressed: (what, page) => {
          pressed = what
          receipts.set(call.toolCallID, { pressed: what, page })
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
        try {
          if (pressed != null && previous?.result == null) return receipt(pressed)
          within.signal.throwIfAborted()
          if (!(await host.ours(call, within)))
            return pressed == null ? { outcome: 'deferred' } : receipt(pressed)
          const page = limits.page()
          if (previous?.result != null) return report(previous.result, page, true)
          let result: PageActionReport
          try {
            result = await carryOut(call, limits)
          } catch (error) {
            if (!(error instanceof SnapshotChanged)) throw error
            result = { outcome: 'failed', text: error.message, includeOutline: true }
          }
          const body = report(result, limits.page(), false)
          receipts.set(call.toolCallID, { result, pressed, page })
          return body
        } catch (error) {
          if (pressed != null) return receipt(pressed)
          if (within.signal.aborted && !call.signal.aborted) return { outcome: 'deferred' }
          if (error instanceof PageChanged) {
            const text =
              'The page changed since the assistant saw it. Ask the user for a fresh message on this page.'
            if (ownerPage && !previous)
              receipts.set(call.toolCallID, {
                result: { outcome: 'failed', text },
                page: ownerPage,
              })
            return answer('failed', text)
          }
          throw error
        }
      }
      try {
        const result = await execute()
        call.signal.throwIfAborted()
        if (call.answerBy != null && Date.now() >= call.answerBy.getTime())
          return pressed == null ? { outcome: 'deferred' } : receipt(pressed)
        return result
      } finally {
        clearTimeout(timer)
        place.leave()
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
