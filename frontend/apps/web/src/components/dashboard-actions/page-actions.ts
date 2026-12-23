import type {
  AgentEvent,
  CustomToolCall,
  CustomToolCallRef,
  CustomToolHandler,
  CustomToolHandlerResult,
  SubmitToolCallResultRequest,
} from '@omnara/sdk'
import * as z from 'zod'

import { ActionRefused, type CapturedPage, PageChanged } from './page-view'

export const clickTool = 'dashboard_click'
export const pointAtTool = 'dashboard_point_at'
export const scrollTool = 'dashboard_scroll'

const clickInput = z.object({ target: z.string().min(1) })
const pointInput = z.object({ target: z.string().min(1), note: z.string().optional() })
const scrollInput = z.object({ target: z.string().min(1), direction: z.enum(['up', 'down']) })

export type ScrollDirection = z.infer<typeof scrollInput>['direction']

const answerDeliveryMs = 500

export interface PageClick {
  what: string
  opened: string | null
}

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

type PersonInput = Extract<AgentEvent, { event_kind: 'agent_input' }>

function saidByAPerson(event: AgentEvent): event is PersonInput {
  return event.event_kind === 'agent_input' && event.input_kind !== 'config_change'
}

type CallOwner = { kind: 'ours'; page: CapturedPage } | { kind: 'another' | 'unknown' | 'unloaded' }

export function whoseCall(
  events: AgentEvent[],
  call: { turnID: string; toolCallID: string },
  actorID: string | undefined,
  pages: ReadonlyMap<string, CapturedPage>,
  olderEventsExist: boolean,
): CallOwner {
  if (actorID == null) return { kind: 'unknown' }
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
  const inputs = turn.filter(saidByAPerson)
  if (inputs.some((input) => input.actor_id !== actorID)) return { kind: 'another' }
  const last = inputs.at(-1)
  if (
    last?.input_kind !== 'content' ||
    last.sequence >= made.sequence ||
    !last.input_idempotency_key
  )
    return { kind: 'another' }
  const page = pages.get(last.input_idempotency_key)
  return page ? { kind: 'ours', page } : { kind: 'another' }
}

export interface PageActionHost {
  ours: (
    call: { turnID: string; toolCallID: string },
    limits: Pick<PageActionLimits, 'signal' | 'deadline'>,
  ) => Promise<boolean>
  read: (
    call: CustomToolCallRef,
    signal: AbortSignal,
  ) => Promise<{ ready: boolean; leftMs: number | undefined }>
  click: (target: string, limits: PageActionLimits) => Promise<PageClick>
  point: (target: string, note: string | undefined, limits: PageActionLimits) => Promise<string>
  scroll: (target: string, direction: ScrollDirection, limits: PageActionLimits) => Promise<void>
  page: (call: CustomToolCall) => CapturedPage
  restoreChat: () => void
}

function answer(outcome: 'succeeded' | 'failed', text: string): SubmitToolCallResultRequest {
  return { outcome, content_blocks: [{ type: 'text', text }] }
}

interface PlaceInLine {
  reached: Promise<void>
  looking: AbortSignal
  leave: () => void
}

interface PageActionReport {
  outcome: 'succeeded' | 'failed'
  text: string
  includeOutline?: true
}

export function createPageTools(host: PageActionHost) {
  let endOfLine: Promise<void> = Promise.resolve()
  const places = new Map<string, PlaceInLine>()

  async function inLine<T>(toolCallID: string, looking: AbortSignal, handle: () => Promise<T>) {
    if (places.has(toolCallID)) return undefined
    let leave: PlaceInLine['leave'] = () => undefined
    const left = new Promise<void>((resolve) => {
      leave = resolve
    })
    const place: PlaceInLine = {
      reached: endOfLine,
      looking,
      leave,
    }
    endOfLine = place.reached.then(() => left)
    places.set(toolCallID, place)
    try {
      return await handle()
    } finally {
      places.delete(toolCallID)
      place.leave()
    }
  }

  async function click(call: CustomToolCall, limits: PageActionLimits): Promise<PageActionReport> {
    const input = clickInput.safeParse(call.input)
    if (!input.success)
      return { outcome: 'failed', text: 'Use the reference of a control from the latest outline.' }
    const done = await host.click(input.data.target, limits).finally(host.restoreChat)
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
    try {
      const what = await host.point(target, note, limits)
      return { outcome: 'succeeded', text: `Pointed at ${what}.` }
    } catch (error) {
      host.restoreChat()
      throw error
    }
  }

  async function scroll(call: CustomToolCall, limits: PageActionLimits): Promise<PageActionReport> {
    const input = scrollInput.safeParse(call.input)
    if (!input.success)
      return {
        outcome: 'failed',
        text: 'Use a reference from the latest outline, and up or down as the direction.',
      }
    const { target, direction } = input.data
    await host.scroll(target, direction, limits)
    return { outcome: 'succeeded', text: `Scrolled ${direction}.`, includeOutline: true }
  }

  const tool =
    (
      carryOut: (call: CustomToolCall, limits: PageActionLimits) => Promise<PageActionReport>,
    ): CustomToolHandler =>
    async (call): Promise<CustomToolHandlerResult> => {
      const place = places.get(call.toolCallID)
      if (place == null) throw new Error(`Page call ${call.toolCallID} was not announced.`)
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
      let pressed: string | undefined
      const limits: PageActionLimits = {
        ...within,
        page: () => {
          const page = host.page(call)
          page.checkRoute()
          if (Date.now() >= deadline) expire()
          within.signal.throwIfAborted()
          return page
        },
        pressed: (what) => {
          pressed = what
        },
        stillWaiting: async () => {
          const asked = Date.now()
          const now = await host.read(call, within.signal).catch(() => null)
          if (now == null || !now.ready) return false
          return now.leftMs == null || asked + now.leftMs - answerDeliveryMs > Date.now()
        },
      }
      const unverifiedPress = (what: string) =>
        answer(
          'succeeded',
          `Clicked ${what}. The outcome is unverified. Ask the user to check it and send a new message from the page where they want to continue.`,
        )
      const execute = async (): Promise<CustomToolHandlerResult> => {
        try {
          within.signal.throwIfAborted()
          if (!(await host.ours(call, within))) return { outcome: 'deferred' }
          let result: PageActionReport
          try {
            result = await carryOut(call, limits)
          } catch (error) {
            if (!(error instanceof ActionRefused)) throw error
            result = { outcome: 'failed', text: error.message, includeOutline: true }
          }
          const page = limits.page()
          return answer(
            result.outcome,
            result.includeOutline
              ? `${result.text}\n\nWhat the user sees now:\n${page.refresh()}`
              : result.text,
          )
        } catch (error) {
          if (pressed != null) return unverifiedPress(pressed)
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
        if (call.answerBy != null && Date.now() >= call.answerBy.getTime())
          return pressed == null ? { outcome: 'deferred' } : unverifiedPress(pressed)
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
      [scrollTool]: tool(scroll),
    } satisfies Record<string, CustomToolHandler>,
  }
}
