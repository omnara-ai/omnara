import type { ModelOutputStreamDelta, ModelStopReason } from '@omnara/sdk'
import { expect, it } from 'vitest'

import { delta } from './agent-chat-test-support'
import { latestLiveText } from './agent-delta-frames'

const live = (...events: ModelOutputStreamDelta[]) =>
  latestLiveText(events.map((event, index) => delta(index + 1, event)))
const start = (block_index: number, kind: 'text' | 'thinking'): ModelOutputStreamDelta => ({
  kind: 'block_start',
  block_index,
  block: { kind },
})
const text = (value: string): ModelOutputStreamDelta => ({
  kind: 'text_delta',
  block_index: 0,
  delta: value,
})
const thought: ModelOutputStreamDelta = { kind: 'thinking_delta', block_index: 1, delta: 'Hmm' }

it('is live until something new starts', () => {
  const written = live(start(0, 'text'), text('Let me see.'))
  expect(live(start(0, 'text'), text('\n'))).toBeUndefined()
  expect(written).toBeDefined()
  expect(live(start(0, 'text'), text('Let me see.'), text('\n'))).toEqual(written)
  expect(live(start(0, 'text'), text('Let me see.'), start(1, 'text'))).toEqual(written)
  expect(live(start(0, 'text'), text('Let me see.'), start(1, 'thinking'))).toBeUndefined()
  expect(live(start(0, 'text'), text('Let me see.'), thought)).toEqual(written)
})

it('follows text added to an earlier block after thinking', () => {
  const opened = [start(0, 'text'), text('Let me see.'), start(1, 'thinking'), thought]
  const resumed = live(...opened, text(' It is'))
  expect(resumed).toBeDefined()
  expect(live(...opened, text(' It is'), text(' 4'))?.key).not.toBe(resumed?.key)
})

it('restarts the wait when a paused reply finishes', () => {
  const stop = { kind: 'message_stop', stop: { reason: 'end_turn', usage: {} } } as const
  expect(live(text('Done'), stop)?.key).not.toBe(live(text('Done'))?.key)
})

it.each<[ModelStopReason, boolean]>([
  ['end_turn', true],
  ['max_tokens', false],
])('reads a %s stop as finished: %s', (reason, finished) => {
  expect(live(text('Done'), { kind: 'message_stop', stop: { reason, usage: {} } })?.finished).toBe(
    finished,
  )
})

it('is not finished when the reply also calls a tool', () => {
  const tool: ModelOutputStreamDelta = {
    kind: 'block_start',
    block_index: 1,
    block: { kind: 'tool_use', tool_call_id: 'call', tool_name: 'run_command' },
  }
  const stop = { kind: 'message_stop', stop: { reason: 'end_turn', usage: {} } } as const
  expect(live(tool, text('Checking'), stop)?.finished).toBe(false)
})
