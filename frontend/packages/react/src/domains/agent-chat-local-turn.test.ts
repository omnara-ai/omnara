import { beforeEach, expect, it } from 'vitest'

import {
  connection,
  event,
  resetChatTestHarness,
  sentIdempotencyKey,
  startSession,
  userInputEvent,
  waitForSnapshot,
} from './agent-chat-test-support'

beforeEach(resetChatTestHarness)

it('targets this tab’s admitted input when the actor lookup or opening page is missing', async () => {
  const session = startSession([])
  const stream = await connection(0)
  await session.sendMessage({ text: 'Queued' }, 'backlog')
  const own = userInputEvent({
    input_idempotency_key: sentIdempotencyKey(),
    agent_input_id: 'mine',
  })
  const output = event({ turn_id: own.turn_id, sequence: 12 })
  await expect(session.localTurnInput([own, output], true)).resolves.toBe('mine')
  stream.push({ event: 'agent_input', data: own })
  await waitForSnapshot(session, (state) => state.messages.some((message) => message.id === own.id))
  await expect(session.localTurnInput([output], true)).resolves.toBe('mine')
  expect(session.localTurnInput([output], false)).toBeUndefined()
  const other = userInputEvent({
    input_idempotency_key: 'another-tab',
    actor_id: 'same-user',
    agent_input_id: 'theirs',
    sequence: 13,
  })
  expect(session.localTurnInput([own, other], true)).toBeUndefined()
  expect(session.localTurnInput([event({ turn_id: 'later', sequence: 14 })], true)).toBeUndefined()
  session.disconnect()
})
