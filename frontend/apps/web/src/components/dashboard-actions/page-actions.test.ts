/** @vitest-environment happy-dom */

import type { AgentEvent, CustomToolCall } from '@omnara/sdk'
import { expect, it, vi } from 'vitest'

import {
  clickTool,
  createPageTools,
  localTurnInput,
  type PageActionHost,
  type PageClick,
  pointAtTool,
  whileLooking,
  whoseCall,
} from './page-actions'
import type { PageMatch } from './page-snapshot'
import { capturePage, releaseFinishedPages } from './page-view'

const me = { actorID: 'me', sent: (key: string | undefined) => key === 'from-this-window' }
const call = { turnID: 't', toolCallID: 'tcl_1' }
let sequence = 0

function said(turnID: string, actorID: string | undefined, key?: string): AgentEvent {
  sequence += 1
  // SAFETY: ownership reads only these fields of an input event.
  return {
    turn_id: turnID,
    event_kind: 'agent_input',
    input_kind: 'content',
    actor_id: actorID,
    input_idempotency_key: key,
    agent_input_id: key,
    sequence,
  } as AgentEvent
}
function reconfigured(turnID: string): AgentEvent {
  sequence += 1
  // SAFETY: ownership reads only these fields of an input event.
  return {
    turn_id: turnID,
    event_kind: 'agent_input',
    input_kind: 'config_change',
    sequence,
  } as AgentEvent
}
function called(turnID: string, ...toolCallIDs: string[]): AgentEvent {
  sequence += 1
  // SAFETY: ownership reads only these fields of a model output event.
  return {
    turn_id: turnID,
    event_kind: 'model_output',
    sequence,
    content_blocks: toolCallIDs.map((id) => ({ type: 'tool_call', tool_call_id: id })),
  } as AgentEvent
}

it.each([
  {
    name: 'their own turn',
    events: () => [called('old'), said('t', 'me', 'from-this-window'), called('t', 'tcl_1')],
    older: true,
  },
  {
    name: 'the first turn there is',
    events: () => [said('t', 'me', 'from-this-window'), called('t', 'tcl_1')],
    older: false,
  },
  {
    name: 'a turn they first spoke in from another window, then from this one',
    events: () => [
      called('old'),
      said('t', 'me', 'from-another-window'),
      said('t', 'me', 'from-this-window'),
      called('t', 'tcl_1'),
    ],
    older: true,
  },
  {
    name: 'a turn in which Omnara also updated the assistant',
    events: () => [
      called('old'),
      said('t', 'me', 'from-this-window'),
      reconfigured('t'),
      called('t', 'tcl_1'),
    ],
    older: true,
  },
])("says a call made in $name is this window's", ({ events, older }) => {
  expect(whoseCall(events(), call, me, older)).toEqual({ kind: 'ours', key: 'from-this-window' })
})

it.each([
  {
    name: 'someone else also spoke in the turn, even with nothing displayed',
    events: () => [
      called('old'),
      said('t', 'me', 'from-this-window'),
      said('t', 'them'),
      called('t', 'tcl_1'),
    ],
    older: true,
  },
  {
    name: 'something unattributed spoke in the turn',
    events: () => [
      called('old'),
      said('t', 'me', 'from-this-window'),
      said('t', undefined),
      called('t', 'tcl_1'),
    ],
    older: true,
  },
  {
    name: 'the same person sent the message from another window, whose outline the refs belong to',
    events: () => [called('old'), said('t', 'me', 'from-another-window'), called('t', 'tcl_1')],
    older: true,
  },
  {
    name: 'this window only spoke after the call was made',
    events: () => [
      called('old'),
      said('t', 'me', 'from-another-window'),
      called('t', 'tcl_1'),
      said('t', 'me', 'from-this-window'),
    ],
    older: true,
  },
])("says a call is another's when $name", ({ events, older }) => {
  expect(whoseCall(events(), call, me, older)).toEqual({ kind: 'another' })
})

it('says the turn is not loaded when it began before the events on hand', () => {
  const events = [said('t', 'me', 'from-this-window'), called('t', 'tcl_1')]
  expect(whoseCall(events, call, me, true)).toEqual({ kind: 'unloaded' })
})

it.each([
  {
    name: 'the model output that made the call has not arrived',
    events: () => [called('old'), said('t', 'me', 'from-this-window'), called('t', 'tcl_other')],
    older: true,
    asker: me,
  },
  {
    name: 'the turn has not arrived',
    events: () => [said('other', 'me', 'from-this-window'), called('other', 'tcl_1')],
    older: false,
    asker: me,
  },
  {
    name: 'who is at the dashboard is not known',
    events: () => [said('t', undefined, 'from-this-window'), called('t', 'tcl_1')],
    older: false,
    asker: { ...me, actorID: undefined },
  },
])('cannot tell yet whose a call is while $name', ({ events, older, asker }) => {
  expect(whoseCall(events(), call, asker, older)).toEqual({ kind: 'unknown' })
})

function deferred<T>() {
  let resolve: (value: T) => void = () => undefined
  const promise = new Promise<T>((done) => {
    resolve = done
  })
  return { promise, resolve }
}

const idle = () => new Promise((resolve) => setTimeout(resolve, 0))

function setup() {
  const element = document.createElement('button')
  let looking = new AbortController()
  const attention = {
    away: () => {
      looking.abort()
    },
    back: () => {
      looking = new AbortController()
    },
  }
  const host = {
    looking: vi.fn(() => looking.signal),
    ours: vi.fn<PageActionHost['ours']>(() => Promise.resolve(true)),
    read: vi.fn<PageActionHost['read']>(() => Promise.resolve({ ready: true, leftMs: 4000 })),
    find: vi.fn<PageActionHost['find']>(() => Promise.resolve({ kind: 'one', element })),
    click: vi.fn<PageActionHost['click']>(() =>
      Promise.resolve({ outcome: 'clicked', what: 'link "Models" [e1]', opened: '/models' }),
    ),
    point: vi.fn<PageActionHost['point']>(() => Promise.resolve()),
    describe: vi.fn((_element: Element) => 'button "New provider" primary [e2]'),
    page: vi.fn(() => ({ ...capturePage(() => '/models'), refresh: () => 'URL: /models' })),
  } satisfies PageActionHost
  const page = createPageTools(host, new Map())
  function call(
    name: typeof clickTool | typeof pointAtTool,
    toolInput: CustomToolCall['input'],
    {
      id = 'tcl_1',
      answerBy = new Date(Date.now() + 5000),
      read = Promise.resolve(),
      delivered = Promise.resolve(),
    }: { id?: string; answerBy?: Date; read?: Promise<void>; delivered?: Promise<void> } = {},
  ) {
    const cancel = new AbortController()
    const result = page.inLine(id, async () => {
      await read
      const answered = await page.tools[name]({
        agentID: 'agt_1',
        toolCallID: id,
        turnID: 'trn_1',
        name,
        input: toolInput,
        answerBy,
        signal: cancel.signal,
      })
      await delivered
      return answered
    })
    return { cancel, result }
  }
  return { host, element, call, attention }
}

const text = (outcome: string, value: string) => ({
  outcome,
  content_blocks: [{ type: 'text', text: value }],
})

it('clicks what was asked for and answers with what the screen shows afterwards', async () => {
  const { host, element, call } = setup()
  await expect(call(clickTool, { target: 'Models' }).result).resolves.toEqual(
    text(
      'succeeded',
      'Clicked link "Models" [e1]. It opened /models.\n\nWhat the user sees now:\nURL: /models',
    ),
  )
  expect(host.find).toHaveBeenCalledExactlyOnceWith('Models', 'click', expect.anything())
  expect(host.click).toHaveBeenCalledExactlyOnceWith(element, expect.anything())
})

it('works to the time the call itself has left, keeping part of it for the answer to arrive', async () => {
  const { host, call } = setup()
  const answerBy = new Date(Date.now() + 1800)
  await call(clickTool, { target: 'Models' }, { answerBy }).result
  expect(host.find.mock.calls[0]?.[2].deadline).toBe(answerBy.getTime() - 500)
})

it.each([
  { now: { ready: true, leftMs: 4000 }, waiting: true },
  { now: { ready: true, leftMs: undefined }, waiting: true },
  { now: { ready: true, leftMs: 300 }, waiting: false },
  { now: { ready: false, leftMs: undefined }, waiting: false },
])('asks Omnara whether the call still waits: $now gives $waiting', async ({ now, waiting }) => {
  const { host, call } = setup()
  host.read.mockResolvedValue(now)
  await call(clickTool, { target: 'Models' }).result
  await expect(host.click.mock.calls[0]?.[1].stillWaiting()).resolves.toBe(waiting)
  expect(host.read.mock.calls[0]?.[1].signal).toBeInstanceOf(AbortSignal)
})

it('counts a slow answer from when it was asked for, so a stale one cannot stretch the time', async () => {
  vi.useFakeTimers()
  try {
    const { host, call } = setup()
    await call(clickTool, { target: 'Models' }).result
    host.read.mockImplementation(async () => {
      await vi.advanceTimersByTimeAsync(5000)
      return { ready: true, leftMs: 4000 }
    })
    await expect(host.click.mock.calls[0]?.[1].stillWaiting()).resolves.toBe(false)
  } finally {
    vi.useRealTimers()
  }
})

it('leaves an expired click result to the server if the browser resumes after its deadline', async () => {
  vi.useFakeTimers()
  try {
    const { host, call } = setup()
    host.click.mockImplementation((_target, limits) => {
      limits.pressed('Create')
      vi.setSystemTime(Date.now() + 6000)
      return Promise.resolve({ outcome: 'clicked', what: 'Create', opened: null })
    })
    await expect(call(clickTool, { target: 'Create' }).result).resolves.toEqual({
      outcome: 'deferred',
    })
  } finally {
    vi.useRealTimers()
  }
})

it('treats a call it cannot ask about as no longer waiting', async () => {
  const { host, call } = setup()
  host.read.mockRejectedValue(new Error('offline'))
  await call(clickTool, { target: 'Models' }).result
  await expect(host.click.mock.calls[0]?.[1].stillWaiting()).resolves.toBe(false)
})

const unresolved: { match: PageMatch; says: string }[] = [
  {
    match: { kind: 'several', refs: ['e4', 'e7'] },
    says: '2 different things on the user\'s screen match "Remove": e4, e7.',
  },
  { match: { kind: 'gone' }, says: '"Remove" is no longer on the user\'s screen.' },
  { match: { kind: 'none' }, says: 'Nothing matching "Remove" is on the user\'s screen.' },
]

it.each(unresolved)('clicks nothing and says why when the target is $match.kind', async (found) => {
  const { match, says } = found
  const { host, call } = setup()
  host.find.mockResolvedValue(match)
  const result = await call(clickTool, { target: 'Remove' }).result
  expect(result).toMatchObject({ outcome: 'failed' })
  expect(JSON.stringify(result)).toContain(JSON.stringify(says).slice(1, -1))
  expect(JSON.stringify(result)).toContain('What the user sees now:')
  expect(host.click).toHaveBeenCalledTimes(0)
})

it('passes on why a click was refused', async () => {
  const why = 'button "Delete" [e3] is disabled, so nothing was clicked.'
  const { host, call } = setup()
  host.click.mockResolvedValue({ outcome: 'refused', why })
  await expect(call(clickTool, { target: 'Delete' }).result).resolves.toEqual(
    text('failed', `${why}\n\nWhat the user sees now:\nURL: /models`),
  )
})

const notOurs: { name: string; arrange: (page: ReturnType<typeof setup>) => void }[] = [
  {
    name: 'the tab is not being looked at',
    arrange: ({ attention }) => {
      attention.away()
    },
  },
  {
    name: 'the call is another person’s or another window’s',
    arrange: ({ host }) => {
      host.ours.mockResolvedValue(false)
    },
  },
]

it.each(notOurs)('leaves a call alone when $name', async ({ arrange }) => {
  const page = setup()
  arrange(page)
  const { host, call } = page
  await expect(call(clickTool, { target: 'Models' }).result).resolves.toEqual({
    outcome: 'deferred',
  })
  expect(host.find).toHaveBeenCalledTimes(0)
})

it('leaves a call alone when the user stops looking before anything is clicked', async () => {
  const { host, call, attention } = setup()
  host.find.mockImplementation((_target, _how, { signal }) => {
    attention.away()
    signal.throwIfAborted()
    return Promise.resolve({ kind: 'none' })
  })
  await expect(call(clickTool, { target: 'Models' }).result).resolves.toEqual({
    outcome: 'deferred',
  })
  expect(host.click).toHaveBeenCalledTimes(0)
})

it('leaves a call alone when the user looked away and back while it was being read', async () => {
  const { host, call, attention } = setup()
  const reading = deferred<undefined>()
  const announced = call(clickTool, { target: 'Models' }, { read: reading.promise })
  attention.away()
  attention.back()
  reading.resolve(undefined)
  await expect(announced.result).resolves.toEqual({ outcome: 'deferred' })
  expect(host.find).toHaveBeenCalledTimes(0)
})

it('leaves a call alone when the user looked away and back while it waited its turn', async () => {
  const { host, call, attention } = setup()
  const clicking = deferred<PageClick>()
  host.click.mockReturnValueOnce(clicking.promise)
  const first = call(clickTool, { target: 'Models' })
  const second = call(clickTool, { target: 'Delete' }, { id: 'tcl_2' })
  await idle()
  attention.away()
  attention.back()
  clicking.resolve({ outcome: 'clicked', what: 'link "Models" [e1]', opened: null })
  await expect(first.result).resolves.toEqual({ outcome: 'deferred' })
  await expect(second.result).resolves.toEqual({ outcome: 'deferred' })
  expect(host.find).toHaveBeenCalledExactlyOnceWith('Models', 'click', expect.anything())
})

it('carries calls out in the order they were announced, whichever is read or claimed first', async () => {
  const { host, call } = setup()
  const reading = deferred<undefined>()
  const claiming = deferred<boolean>()
  host.ours.mockImplementation(({ toolCallID }) =>
    toolCallID === 'tcl_1' ? claiming.promise : Promise.resolve(true),
  )
  const first = call(clickTool, { target: 'Open menu' }, { read: reading.promise })
  const second = call(clickTool, { target: 'Inside the menu' }, { id: 'tcl_2' })
  await idle()
  reading.resolve(undefined)
  await idle()
  claiming.resolve(true)
  await Promise.all([first.result, second.result])
  expect(host.find.mock.calls.map(([target]) => target)).toEqual(['Open menu', 'Inside the menu'])
})

it('carries out the next call while the answer to the one before is still being delivered', async () => {
  const { call } = setup()
  const delivering = deferred<undefined>()
  const first = call(clickTool, { target: 'Models' }, { delivered: delivering.promise })
  const second = call(clickTool, { target: 'New provider' }, { id: 'tcl_2' })
  await expect(second.result).resolves.toMatchObject({ outcome: 'succeeded' })
  delivering.resolve(undefined)
  await expect(first.result).resolves.toMatchObject({ outcome: 'succeeded' })
})

it('carries a call out once when it is announced again while it is in line', async () => {
  const { host, call } = setup()
  const clicking = deferred<PageClick>()
  host.click.mockReturnValueOnce(clicking.promise)
  const first = call(clickTool, { target: 'Models' })
  const again = call(clickTool, { target: 'Models' })
  await idle()
  clicking.resolve({ outcome: 'clicked', what: 'link "Models" [e1]', opened: null })
  await expect(first.result).resolves.toMatchObject({ outcome: 'succeeded' })
  await expect(again.result).resolves.toBeUndefined()
  expect(host.click).toHaveBeenCalledTimes(1)
})

it('reports a point when the cursor arrives and holds the next call until then', async () => {
  const arriving = deferred<undefined>()
  const { host, element, call } = setup()
  host.point.mockReturnValue(arriving.promise)
  const first = call(pointAtTool, { target: 'New provider', note: 'Start here' })
  const next = call(clickTool, { target: 'Models' }, { id: 'tcl_2' })
  await idle()
  expect(host.find).toHaveBeenCalledTimes(1)
  expect(host.point).toHaveBeenCalledExactlyOnceWith(
    { element, note: 'Start here' },
    expect.anything(),
  )
  arriving.resolve(undefined)
  await expect(first.result).resolves.toEqual(
    text('succeeded', 'Pointed at button "New provider" primary [e2]. The user can see it marked.'),
  )
  await next.result
  expect(host.find).toHaveBeenCalledTimes(2)
})

it('only closes the latest local input in a completely observed active turn', async () => {
  const own = said('t', 'me', 'from-this-window')
  const input = (events: AgentEvent[], hasOlderMessages = false, isWorking = true) =>
    localTurnInput(
      {
        events,
        hasOlderMessages,
        isWorking,
        pendingConversationInput: () => undefined,
        sentInput: me.sent,
      },
      me.actorID,
    )
  await expect(input([own])).resolves.toBe('from-this-window')
  await expect(input([own], true)).resolves.toBeUndefined()
  await expect(input([own], false, false)).resolves.toBeUndefined()
  await expect(input([own, said('t', 'other')])).resolves.toBeUndefined()
  await expect(input([own, said('t', 'me', 'other-tab')])).resolves.toBeUndefined()
  await expect(input([own, said('later', 'other')])).resolves.toBeUndefined()
})

it('resolves a close pressed during a send to the initiating input even without an SSE event', async () => {
  const accepted = deferred<string>()
  const close = localTurnInput(
    {
      events: [],
      hasOlderMessages: false,
      isWorking: false,
      pendingConversationInput: () => accepted.promise,
      sentInput: me.sent,
    },
    undefined,
  )
  accepted.resolve('new-input')
  await expect(close).resolves.toBe('new-input')
})

it('never carries out a call that was called off while it waited for the one before it', async () => {
  const clicking = deferred<PageClick>()
  const { host, call } = setup()
  host.click.mockReturnValue(clicking.promise)
  const first = call(clickTool, { target: 'Models' })
  const second = call(clickTool, { target: 'Delete' }, { id: 'tcl_2' })
  const called = expect(second.result).rejects.toThrow('called off')
  await idle()
  second.cancel.abort(new Error('called off'))
  clicking.resolve({ outcome: 'clicked', what: 'link "Models" [e1]', opened: null })
  await expect(first.result).resolves.toMatchObject({ outcome: 'succeeded' })
  await called
  expect(host.find).toHaveBeenCalledExactlyOnceWith('Models', 'click', expect.anything())
  expect(host.click).toHaveBeenCalledTimes(1)
})

it('calls off work under way when the tab is hidden, and starts afresh once it is back in view', () => {
  const show = (state: DocumentVisibilityState) => {
    vi.spyOn(document, 'visibilityState', 'get').mockReturnValue(state)
    document.dispatchEvent(new Event('visibilitychange'))
  }
  show('visible')
  const looking = whileLooking()
  try {
    const before = looking.signal()
    expect(before.aborted).toBe(false)
    show('hidden')
    expect(before.aborted).toBe(true)
    expect(looking.signal().aborted).toBe(true)
    show('visible')
    const after = looking.signal()
    expect(after.aborted).toBe(false)
    expect(before.aborted).toBe(true)
    looking.stop()
    expect(after.aborted).toBe(true)
  } finally {
    looking.stop()
    vi.restoreAllMocks()
  }
})

it('drops finished turn snapshots while keeping the active and unadmitted inputs', () => {
  const view = capturePage(() => '/')
  const inputs = new Map([
    ['old', view],
    ['current', view],
    ['queued', view],
    ['in flight', view],
  ])
  const events = [said('previous', 'me', 'old'), said('now', 'me', 'current')]
  releaseFinishedPages(inputs, events, true)
  expect([...inputs.keys()]).toEqual(['current', 'queued', 'in flight'])
  releaseFinishedPages(inputs, events, false)
  expect([...inputs.keys()]).toEqual(['queued', 'in flight'])
})
