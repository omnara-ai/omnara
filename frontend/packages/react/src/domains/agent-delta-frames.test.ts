import type { ModelStopReason } from '@omnara/sdk'
import { expect, it } from 'vitest'

import { delta } from './agent-chat-test-support'
import { liveReplyState } from './agent-delta-frames'

it.each<[ModelStopReason, string]>([
  ['end_turn', 'finished'],
  ['max_tokens', 'streaming'],
])('reads a %s stop as %s', (reason, state) => {
  const text = delta(1, { kind: 'text_delta', block_index: 0, delta: 'Done' })
  const stop = delta(2, { kind: 'message_stop', stop: { reason, usage: {} } })
  expect(liveReplyState([text])).toBe('streaming')
  expect(liveReplyState([text, stop])).toBe(state)
})
