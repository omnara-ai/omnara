import { ApiError } from '@omnara/sdk'
import { QueryClient } from '@tanstack/react-query'
import { beforeEach, expect, it, vi } from 'vitest'

import { agentChatHistoryQueryKey } from './agent-chat-history'
import {
  acceptedInput,
  chatTransport,
  client,
  connection,
  event,
  resetChatTestHarness,
  scope,
  sentIdempotencyKey,
  startSession,
  toolResultEvent,
  userInputEvent,
  waitForSnapshot,
} from './agent-chat-test-support'
import type { CreateAgentInputResult } from './agent-chat-types'

const transport = chatTransport()

beforeEach(resetChatTestHarness)

it('targets this tab’s admitted input when the actor lookup or opening page is missing', async () => {
  const session = startSession([])
  const stream = await connection(0)
  await session.sendMessage({ text: 'Queued' }, 'backlog')
  const key = sentIdempotencyKey()
  const own = userInputEvent({
    input_idempotency_key: key,
    agent_input_id: 'mine',
  })
  const output = event({ turn_id: own.turn_id, sequence: 12 })
  await expect(session.localTurnInputKey([own, output], true)).resolves.toBe(key)
  const late = toolResultEvent({ turn_id: 'previous-turn', turn_sequence: 1, sequence: 13 })
  await expect(session.localTurnInputKey([own, late], true)).resolves.toBe(key)
  stream.push({ event: 'agent_input', data: own })
  await waitForSnapshot(session, (state) => state.messages.some((message) => message.id === own.id))
  await expect(session.localTurnInputKey([output], true)).resolves.toBe(key)
  await expect(session.localTurnInputKey([output], false)).resolves.toBeUndefined()
  const other = userInputEvent({
    input_idempotency_key: 'another-tab',
    actor_id: 'same-user',
    agent_input_id: 'theirs',
    sequence: 13,
  })
  await expect(session.localTurnInputKey([own, other], true)).resolves.toBeUndefined()
  await expect(
    session.localTurnInputKey([event({ turn_id: 'later', sequence: 14 })], true),
  ).resolves.toBeUndefined()
  session.disconnect()
})

it('waits for the in-flight send before returning its key after close', async () => {
  let accept!: (value: CreateAgentInputResult) => void
  transport.createAgentInput.mockImplementationOnce(
    () =>
      new Promise((resolve) => {
        accept = resolve
      }),
  )
  const session = startSession([])
  const sending = session.sendMessage({ text: 'Start' })
  const key = sentIdempotencyKey()
  const whileSending = session.localTurnInputKey([], false)
  session.disconnect()
  const cancel = vi.fn()
  void whileSending.then(cancel)
  await Promise.resolve()
  expect(cancel).not.toHaveBeenCalled()
  accept(acceptedInput('own-input', 'Start'))
  await sending
  await expect(whileSending).resolves.toBe(key)
  await expect(session.localTurnInputKey([], false)).resolves.toBe(key)
  await expect(
    session.localTurnInputKey([userInputEvent({ input_idempotency_key: key })], false),
  ).resolves.toBeUndefined()
})

it('does not target a queued follow-up or an unacknowledged rejection on close', async () => {
  const session = startSession([])
  await session.sendMessage({ text: 'Later' }, 'backlog')
  await expect(session.localTurnInputKey([], false)).resolves.toBeUndefined()
  transport.createAgentInput.mockRejectedValueOnce(new ApiError(409, 'Full', 'agent_backlog_full'))
  const send = session.sendMessage({ text: 'Start' })
  const pending = session.localTurnInputKey([], false)
  await expect(send).rejects.toThrow('Full')
  await expect(pending).resolves.toBeUndefined()
  session.disconnect()
})

it('retains the closing key when paged history confirms the send during the grace period', async () => {
  vi.useFakeTimers()
  const cache = new QueryClient()
  const session = startSession([], client(), cache)
  transport.createAgentInput.mockRejectedValueOnce(new Error('response lost'))
  try {
    const send = session.sendMessage({ text: 'Hello' })
    const closing = session.localTurnInputKey([], false)
    const key = sentIdempotencyKey()
    await vi.advanceTimersByTimeAsync(0)
    cache.setQueryData(agentChatHistoryQueryKey(scope), {
      pages: [
        { data: [userInputEvent({ input_idempotency_key: 'another-tab' })] },
        { data: [userInputEvent({ input_idempotency_key: key, agent_input_id: 'recovered' })] },
      ],
      pageParams: [0, 12],
    })
    await vi.advanceTimersByTimeAsync(1)
    await send
    await expect(closing).resolves.toBe(key)
    expect(session.getData().localInputs).toEqual([])
  } finally {
    session.disconnect()
    vi.useRealTimers()
  }
})
