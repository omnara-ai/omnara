import { AgentEventStreamError, ApiError } from '@omnara/sdk'
import { listCronTriggersQueryKey } from '@omnara/sdk/tanstack'
import { QueryClient, type QueryKey } from '@tanstack/react-query'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import {
  chatTransport,
  client,
  connection,
  createChatTestSession,
  event,
  messageText,
  read,
  resetChatTestHarness,
  scope,
  sentIdempotencyKey,
  startSession,
  toolCallBlock,
  toolResultEvent,
  userInputEvent,
  waitForSnapshot,
} from './agent-chat-test-support'
import { sourceHint } from './agent-chat-transport'
import type { CreateAgentInputResult } from './agent-chat-types'
import { agentInputBacklogQueryKey } from './agent-input-backlog'

const transport = chatTransport()

function acceptedInput(id: string, text: string): CreateAgentInputResult {
  return {
    data: {
      agent_input: {
        id,
        agent_id: 'agent',
        state: 'received',
        delivery_mode: 'queued',
        input_kind: 'content',
        content_blocks: [{ type: 'text', text }],
        queued_at: '2026-07-14T00:00:00Z',
      },
    },
  }
}

describe('AgentChatSession input lifecycle', () => {
  beforeEach(resetChatTestHarness)

  it('surfaces backlog rejection without a phantom message or automatic retry', async () => {
    const message =
      'This agent already has 50 pending messages. Wait for messages to be processed or cancel a pending message, then try again.'
    transport.createAgentInput.mockRejectedValueOnce(
      new ApiError(409, message, 'agent_backlog_full'),
    )
    const session = startSession([])
    await connection(0)
    try {
      await expect(session.sendMessage({ text: 'Hello' })).rejects.toThrow(message)
      expect(read(session).error?.message).toBe(message)
      expect(read(session).messages).toEqual([])
      expect(transport.createAgentInput).toHaveBeenCalledTimes(1)
    } finally {
      session.disconnect()
    }
  })

  it('retains the initiating input acknowledgement across close before SSE, including a send still in flight', async () => {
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
    const whileSending = session.pendingConversationInput([])
    session.disconnect()
    accept(acceptedInput('own-input', 'Start'))
    await sending
    await expect(whileSending).resolves.toBe('own-input')
    await expect(session.pendingConversationInput([])).resolves.toBe('own-input')
    expect(
      session.pendingConversationInput([userInputEvent({ input_idempotency_key: key })]),
    ).toBeUndefined()
  })

  it('does not target a queued follow-up or an unacknowledged rejection on close', async () => {
    const session = startSession([])
    await session.sendMessage({ text: 'Later' }, 'backlog')
    expect(session.pendingConversationInput([])).toBeUndefined()
    transport.createAgentInput.mockRejectedValueOnce(
      new ApiError(409, 'Full', 'agent_backlog_full'),
    )
    const send = session.sendMessage({ text: 'Start' })
    const pending = session.pendingConversationInput([])
    await expect(send).rejects.toThrow('Full')
    await expect(pending).resolves.toBeUndefined()
    session.disconnect()
  })

  it('waits for the history cursor before opening the event stream', async () => {
    const session = createChatTestSession()
    session.subscribe(() => undefined)

    await Promise.resolve()
    expect(transport.openAgentEventStream).not.toHaveBeenCalled()

    session.start(42)
    await connection(0)
    expect(transport.openAgentEventStream).toHaveBeenCalledWith(
      expect.objectContaining({
        query: { after_sequence: 42, stream_deltas: true },
      }),
    )
    session.disconnect()
  })

  it('hydrates the event log into messages and reports an idle turn as ready', async () => {
    const session = startSession([
      userInputEvent(),
      event({ sequence: 12, content_blocks: [{ type: 'text', text: 'Hi there' }] }),
    ])
    await connection(0)
    const snapshot = read(session)

    expect(snapshot.status).toBe('ready')
    expect(snapshot.messages).toHaveLength(2)
    expect(snapshot.messages[0]).toMatchObject({ role: 'user' })
    expect(snapshot.messages[1]).toMatchObject({ id: 'turn:turn', role: 'assistant' })
    expect(messageText(snapshot.messages[1])).toEqual(['Hi there'])
    session.disconnect()
  })

  it('hands a tool call update to its listeners and keeps consuming the stream', async () => {
    const session = startSession()
    const updates = vi.fn()
    session.toolCallUpdates.subscribe(updates)
    const stream = await connection(0)

    stream.push({
      event: 'tool_call_update',
      data: {
        org_id: 'org',
        project_id: 'project',
        agent_id: 'agent',
        agent_profile_id: null,
        parent_agent_id: null,
        root_agent_id: 'agent',
        tool_call_id: 'tcl_123',
        state: 'ready',
      },
    })
    stream.push({ event: 'agent_input', data: userInputEvent() })

    const snapshot = await waitForSnapshot(
      session,
      (state) => state.messages.at(-1)?.id === 'input-event',
    )
    expect(snapshot.error).toBeUndefined()
    expect(updates).toHaveBeenCalledExactlyOnceWith(
      expect.objectContaining({ tool_call_id: 'tcl_123', state: 'ready' }),
    )
    session.disconnect()
  })

  it('reports a durable tool result to tool call listeners as the call completing', async () => {
    const session = startSession()
    const updates = vi.fn()
    session.toolCallUpdates.subscribe(updates)
    const stream = await connection(0)

    stream.push({ event: 'tool_result', data: toolResultEvent({ tool_call_id: 'tcl_456' }) })

    await vi.waitFor(() => {
      expect(updates).toHaveBeenCalledExactlyOnceWith(
        expect.objectContaining({ agent_id: 'agent', tool_call_id: 'tcl_456', state: 'completed' }),
      )
    })
    session.disconnect()
  })

  it('refreshes the backlog and schedules when a scheduling tool completes', async () => {
    const queryClient = new QueryClient()
    const sessionClient = client()
    const invalidate = vi.spyOn(queryClient, 'invalidateQueries')
    const toolFinished = (toolCallID: string) => (state: ReturnType<typeof read>) =>
      state.messages.some((message) =>
        message.parts.some(
          (part) =>
            part.type === 'dynamic-tool' &&
            part.toolCallId === toolCallID &&
            part.state === 'output-available',
        ),
      )
    const session = startSession([userInputEvent()], sessionClient, queryClient)
    const stream = await connection(0)
    stream.push({
      event: 'model_output',
      data: event({
        sequence: 12,
        content_blocks: [
          { ...toolCallBlock('call_schedule'), name: 'create_scheduled_message' },
          toolCallBlock('call_shell'),
        ],
      }),
    })
    const refreshed = (queryKey: QueryKey) =>
      invalidate.mock.calls.some(
        ([filters]) => JSON.stringify(filters?.queryKey) === JSON.stringify(queryKey),
      )
    const backlogKey = agentInputBacklogQueryKey(sessionClient, scope)
    const schedulesKey = listCronTriggersQueryKey({
      path: { orgID: scope.orgID, projectID: scope.projectID },
      client: sessionClient,
    })

    stream.push({
      event: 'tool_result',
      data: toolResultEvent({ sequence: 13, tool_call_id: 'call_shell' }),
    })
    await waitForSnapshot(session, toolFinished('call_shell'))
    expect(refreshed(backlogKey)).toBe(false)
    expect(refreshed(schedulesKey)).toBe(false)

    stream.push({
      event: 'tool_result',
      data: toolResultEvent({ sequence: 14, tool_call_id: 'call_schedule' }),
    })
    await waitForSnapshot(session, toolFinished('call_schedule'))
    expect(refreshed(backlogKey)).toBe(true)
    expect(refreshed(schedulesKey)).toBe(true)
    session.disconnect()
  })

  it('reports an in-flight turn as streaming after hydration', async () => {
    const session = startSession([
      userInputEvent(),
      event({
        sequence: 12,
        content_blocks: [toolCallBlock()],
      }),
    ])
    await connection(0)
    const snapshot = read(session)
    expect(snapshot.status).toBe('streaming')

    const stream = await connection(0)
    stream.push({
      event: 'tool_result',
      data: toolResultEvent({
        sequence: 13,
        tool_call_id: 'call',
        content_blocks: [{ type: 'text', text: '/workspace' }],
      }),
    })
    stream.push({
      event: 'model_output',
      data: event({ sequence: 14, content_blocks: [{ type: 'text', text: 'Done' }] }),
    })
    const finished = await waitForSnapshot(session, (s) => s.status === 'ready')

    const assistant = finished.messages.at(-1)
    expect(
      assistant?.parts.find((part) => part.type === 'dynamic-tool' && part.toolCallId === 'call'),
    ).toMatchObject({ state: 'output-available' })
    expect(messageText(assistant)).toEqual(['Done'])
    session.disconnect()
  })

  it('sends a message with an idempotency key and swaps the optimistic copy for the durable event', async () => {
    const session = startSession()
    await connection(0)

    const send = session.sendMessage({ text: 'Hello' })
    const submitted = read(session)
    expect(submitted.status).toBe('submitted')
    expect(submitted.messages.at(-1)).toMatchObject({ role: 'user' })
    expect(messageText(submitted.messages.at(-1))).toEqual(['Hello'])
    await send

    expect(transport.createAgentInput).toHaveBeenCalledWith(
      expect.objectContaining({
        path: scope,
        headers: { 'Idempotency-Key': sentIdempotencyKey() },
        body: {
          content_blocks: [{ type: 'text', text: 'Hello' }],
        },
      }),
    )
    const accepted = read(session)
    expect(accepted.messages.some((message) => message.id.startsWith('local:'))).toBe(true)
    expect(session.getData().localInputs).toMatchObject([{ agentInputID: 'input-1' }])
    expect(session.sentInput(sentIdempotencyKey())).toBe(true)
    expect(session.sentInput('sent-from-another-window')).toBe(false)

    const stream = await connection(0)
    stream.push({
      event: 'agent_input',
      data: userInputEvent({ input_idempotency_key: sentIdempotencyKey() }),
    })
    const streaming = await waitForSnapshot(session, (state) =>
      state.messages.some((message) => message.id === 'input-event'),
    )
    const userMessages = streaming.messages.filter((message) => message.role === 'user')
    expect(userMessages).toHaveLength(1)
    expect(userMessages[0]?.id).toBe('input-event')
    session.disconnect()
  })

  it('prepends the hidden source hint when one is given', async () => {
    const session = startSession()
    await connection(0)

    await session.sendMessage({ text: 'Hello' }, 'conversation', () =>
      Promise.resolve(sourceHint('cli')),
    )

    expect(transport.createAgentInput).toHaveBeenCalledWith(
      expect.objectContaining({
        body: {
          content_blocks: [
            {
              type: 'text',
              text: 'This message came from the Omnara CLI. Reply with normal assistant text unless explicitly asked to send a message through an integration.',
              metadata: { omnara_hidden: 'true' },
            },
            { type: 'text', text: 'Hello' },
          ],
        },
      }),
    )
    session.disconnect()
  })

  it('keeps accepted conversation attachments visible until their durable echo', async () => {
    const session = startSession()
    await connection(0)
    const attachment = {
      data: 'aGk=',
      mediaType: 'text/plain' as const,
      filename: 'notes.txt',
      sizeBytes: 2,
    }

    const send = session.sendMessage({ text: '', attachments: [attachment] })

    expect(read(session).messages.at(-1)?.parts).toMatchObject([
      { type: 'data-media', data: attachment },
    ])
    await send
    expect(transport.createAgentInput).toHaveBeenCalledWith(
      expect.objectContaining({
        body: {
          content_blocks: [
            {
              type: 'media',
              media_type: 'text/plain',
              filename: 'notes.txt',
              data: 'aGk=',
            },
          ],
        },
      }),
    )
    expect(session.getData().localInputs[0]?.attachments).toEqual([attachment])
    expect(read(session).messages.at(-1)?.parts).toMatchObject([
      { type: 'data-media', data: attachment },
    ])
    session.disconnect()
  })

  it('retains accepted immediate attachments until their durable echo arrives', async () => {
    transport.createAgentInput.mockResolvedValueOnce({
      data: {
        agent_input: {
          ...acceptedInput('input-1', '').data.agent_input,
          delivery_mode: 'immediate',
        },
      },
    })
    const session = startSession()
    await connection(0)
    const attachment = {
      data: 'aGk=',
      mediaType: 'text/plain' as const,
      filename: 'notes.txt',
      sizeBytes: 2,
    }

    await session.sendMessage({ text: '', attachments: [attachment] }, 'backlog')

    expect(session.getData().localInputs[0]?.attachments).toEqual([attachment])
    session.disconnect()
  })

  it('keeps overlapping sends visible through reversed responses and events', async () => {
    let resolveFirst!: (value: ReturnType<typeof acceptedInput>) => void
    let resolveSecond!: (value: ReturnType<typeof acceptedInput>) => void
    transport.createAgentInput
      .mockImplementationOnce(() => new Promise((resolve) => (resolveFirst = resolve)))
      .mockImplementationOnce(() => new Promise((resolve) => (resolveSecond = resolve)))
    const session = startSession()
    const stream = await connection(0)

    const firstSend = session.sendMessage({ text: 'First' })
    const firstKey = sentIdempotencyKey(0)
    const secondSend = session.sendMessage({ text: 'Second' })
    const secondKey = sentIdempotencyKey(1)
    expect(read(session).messages.flatMap(messageText)).toEqual(['First', 'Second'])

    resolveSecond(acceptedInput('input-2', 'Second'))
    await secondSend
    expect(read(session).messages.flatMap(messageText)).toEqual(['First', 'Second'])

    stream.push({
      event: 'agent_input',
      data: userInputEvent({
        id: 'second-event',
        sequence: 12,
        agent_input_id: 'input-2',
        input_idempotency_key: secondKey,
        content_blocks: [{ type: 'text', text: 'Second' }],
      }),
    })
    await waitForSnapshot(session, (state) =>
      state.messages.some((message) => message.id === 'second-event'),
    )
    expect(read(session).messages.flatMap(messageText)).toEqual(['Second', 'First'])

    resolveFirst(acceptedInput('input-1', 'First'))
    await firstSend
    stream.push({
      event: 'agent_input',
      data: userInputEvent({
        id: 'first-event',
        sequence: 13,
        agent_input_id: 'input-1',
        input_idempotency_key: firstKey,
        content_blocks: [{ type: 'text', text: 'First' }],
      }),
    })
    const settled = await waitForSnapshot(session, (state) =>
      state.messages.some((message) => message.id === 'first-event'),
    )
    expect(settled.messages.filter((message) => message.role === 'user')).toHaveLength(2)
    expect(settled.messages.some((message) => message.id.startsWith('local:'))).toBe(false)
    session.disconnect()
  })

  it('revalidates a seeded backlog cache after a send is accepted', async () => {
    const queryClient = new QueryClient()
    const sessionClient = client()
    const queryKey = agentInputBacklogQueryKey(sessionClient, scope)
    queryClient.setQueryData(queryKey, { data: [], next_cursor: null })
    const invalidate = vi.spyOn(queryClient, 'invalidateQueries')
    const session = startSession([], sessionClient, queryClient)
    await connection(0)

    await session.sendMessage({ text: 'Hello' }, 'backlog')

    expect(queryClient.getQueryData<{ data: { id: string }[] }>(queryKey)?.data).toMatchObject([
      { id: 'input-1' },
    ])
    expect(invalidate).toHaveBeenCalledWith({ queryKey })
    session.disconnect()
  })

  it('does not clear another pending send when one request fails', async () => {
    let rejectFirst!: (reason: Error) => void
    let resolveSecond!: (value: ReturnType<typeof acceptedInput>) => void
    transport.createAgentInput
      .mockImplementationOnce(() => new Promise((_resolve, reject) => (rejectFirst = reject)))
      .mockImplementationOnce(() => new Promise((resolve) => (resolveSecond = resolve)))
    const session = startSession()
    const stream = await connection(0)

    const firstSend = session.sendMessage({ text: 'First' })
    const secondSend = session.sendMessage({ text: 'Second' })
    const secondKey = sentIdempotencyKey(1)
    rejectFirst(new ApiError(422, 'first failed'))
    await expect(firstSend).rejects.toThrow('first failed')
    expect(read(session).messages.flatMap(messageText)).toEqual(['Second'])

    resolveSecond(acceptedInput('input-2', 'Second'))
    await secondSend
    expect(read(session).messages.flatMap(messageText)).toEqual(['Second'])
    stream.push({
      event: 'agent_input',
      data: userInputEvent({
        id: 'second-event',
        sequence: 12,
        agent_input_id: 'input-2',
        input_idempotency_key: secondKey,
        content_blocks: [{ type: 'text', text: 'Second' }],
      }),
    })
    const settled = await waitForSnapshot(session, (state) =>
      state.messages.some((message) => message.id === 'second-event'),
    )
    expect(settled.messages.filter((message) => message.role === 'user')).toHaveLength(1)
    expect(settled.messages.some((message) => message.id.startsWith('local:'))).toBe(false)
    session.disconnect()
  })

  it('keeps teammate and own durable inputs distinct after a send is accepted', async () => {
    const session = startSession()
    await connection(0)
    const stream = await connection(0)

    await session.sendMessage({ text: 'Hello' })

    stream.push({
      event: 'agent_input',
      data: userInputEvent({
        id: 'teammate-event',
        sequence: 12,
        agent_input_id: 'teammate-input',
        input_idempotency_key: 'teammate-key',
        content_blocks: [{ type: 'text', text: 'Hello' }],
      }),
    })
    await waitForSnapshot(session, (state) => state.messages.some((m) => m.id === 'teammate-event'))
    const teammateLoaded = read(session)
    expect(teammateLoaded.messages.some((message) => message.id.startsWith('local:'))).toBe(true)
    expect(teammateLoaded.messages.filter((message) => message.role === 'user')).toHaveLength(2)

    stream.push({
      event: 'agent_input',
      data: userInputEvent({
        id: 'own-event',
        sequence: 13,
        input_idempotency_key: sentIdempotencyKey(),
      }),
    })
    const durable = await waitForSnapshot(session, (state) =>
      state.messages.some((message) => message.id === 'own-event'),
    )
    expect(durable.messages.some((message) => message.id === 'own-event')).toBe(true)
    expect(durable.messages.some((message) => message.id.startsWith('local:'))).toBe(false)
    expect(durable.messages.filter((message) => message.role === 'user')).toHaveLength(2)
    session.disconnect()
  })

  it('clears the pending send the moment its durable event outraces the send response', async () => {
    let resolveSend!: (value: ReturnType<typeof acceptedInput>) => void
    transport.createAgentInput.mockImplementation(
      () => new Promise((resolve) => (resolveSend = resolve)),
    )
    const session = startSession()
    await connection(0)
    const stream = await connection(0)

    const send = session.sendMessage({ text: 'Hello' })
    stream.push({
      event: 'agent_input',
      data: userInputEvent({ input_idempotency_key: sentIdempotencyKey() }),
    })
    const raced = await waitForSnapshot(session, (state) =>
      state.messages.some((m) => m.id === 'input-event'),
    )
    expect(raced.messages.some((message) => message.id.startsWith('local:'))).toBe(false)
    expect(raced.messages.filter((message) => message.role === 'user')).toHaveLength(1)

    resolveSend(acceptedInput('input-1', 'Hello'))
    await send
    const settled = read(session)
    expect(settled.messages.some((message) => message.id.startsWith('local:'))).toBe(false)
    expect(settled.messages.filter((message) => message.role === 'user')).toHaveLength(1)
    session.disconnect()
  })

  it.each([
    ['network error', new Error('response lost')],
    ['request timeout', new ApiError(408, 'request timed out')],
    ['rate limit', new ApiError(429, 'rate limited')],
    ['server error', new ApiError(503, 'service unavailable')],
  ])(
    'restores a %s after the confirmation grace and reuses its idempotency key',
    async (_name, error) => {
      vi.useFakeTimers()
      transport.createAgentInput.mockRejectedValueOnce(error)
      const queryClient = new QueryClient()
      const invalidate = vi.spyOn(queryClient, 'invalidateQueries').mockResolvedValue()
      const session = startSession([], client(), queryClient)
      await connection(0)

      try {
        const send = session.sendMessage({ text: 'Hello' })
        const rejected = expect(send).rejects.toThrow()
        await vi.advanceTimersByTimeAsync(1)
        await rejected
        expect(read(session).messages).toEqual([])
        expect(read(session).error).toBeDefined()
        expect(invalidate).toHaveBeenCalledWith({
          queryKey: [expect.objectContaining({ _id: 'listQueuedBacklogInputs' })],
        })

        await session.sendMessage({ text: 'Hello' })
        expect(transport.createAgentInput).toHaveBeenCalledTimes(2)
        expect(sentIdempotencyKey(1)).toBe(sentIdempotencyKey(0))
      } finally {
        session.disconnect()
        vi.useRealTimers()
      }
    },
  )

  it('retries the exact hidden context after navigation and an ambiguous failure', async () => {
    vi.useFakeTimers()
    transport.createAgentInput.mockRejectedValueOnce(new Error('response lost'))
    const session = startSession([])
    await connection(0)
    const originalHint = 'Dashboard context: org-one, project-one'
    const firstHint = vi.fn().mockResolvedValue(originalHint)
    const changedHint = vi.fn().mockResolvedValue('Dashboard context: org-two, project-two')
    try {
      const rejected = expect(
        session.sendMessage({ text: 'Create it here' }, 'conversation', firstHint),
      ).rejects.toThrow('response lost')
      await vi.advanceTimersByTimeAsync(1)
      await rejected
      await session.sendMessage({ text: 'Create it here' }, 'conversation', changedHint)
      expect(changedHint).not.toHaveBeenCalled()
      expect(sentIdempotencyKey(1)).toBe(sentIdempotencyKey(0))
      const first = transport.createAgentInput.mock.calls[0]?.[0]
      const second = transport.createAgentInput.mock.calls[1]?.[0]
      expect(second?.body).toEqual(first?.body)
      expect(second?.body.content_blocks[0]).toEqual({
        type: 'text',
        text: originalHint,
        metadata: { omnara_hidden: 'true' },
      })
      expect(read(session).messages.flatMap(messageText)).not.toContain(originalHint)
    } finally {
      session.disconnect()
      vi.useRealTimers()
    }
  })

  it('preserves a failed send and its retry identity when the last subscriber leaves during confirmation', async () => {
    vi.useFakeTimers()
    transport.createAgentInput.mockRejectedValueOnce(new Error('response lost'))
    const session = createChatTestSession()
    session.start(0)
    const unsubscribe = session.subscribe(() => undefined)
    await connection(0)
    const originalHint = vi.fn().mockResolvedValue('Original page context')
    const changedHint = vi.fn().mockResolvedValue('Different page context')
    try {
      const rejected = expect(
        session.sendMessage({ text: 'Keep this draft' }, 'conversation', originalHint),
      ).rejects.toThrow('response lost')
      await vi.advanceTimersByTimeAsync(0)
      unsubscribe()
      expect(transport.openAgentEventStream.mock.calls[0]?.[0].signal?.aborted).toBe(true)
      await vi.advanceTimersByTimeAsync(1)
      await rejected
      expect(read(session).messages).toEqual([])
      expect(read(session).error?.message).toBe('response lost')

      const stop = session.subscribe(() => undefined)
      await session.sendMessage({ text: 'Keep this draft' }, 'conversation', changedHint)
      expect(changedHint).not.toHaveBeenCalled()
      expect(sentIdempotencyKey(1)).toBe(sentIdempotencyKey(0))
      expect(transport.createAgentInput.mock.calls[1]?.[0].body).toEqual(
        transport.createAgentInput.mock.calls[0]?.[0].body,
      )
      stop()
    } finally {
      session.disconnect()
      vi.useRealTimers()
    }
  })

  it('accepts an in-flight send while unsubscribed and reconciles one echo on resubscription', async () => {
    let resolveSend!: (value: CreateAgentInputResult) => void
    transport.createAgentInput.mockReturnValueOnce(
      new Promise((resolve) => {
        resolveSend = resolve
      }),
    )
    const session = createChatTestSession()
    session.start(0)
    const unsubscribe = session.subscribe(() => undefined)
    await connection(0)
    const send = session.sendMessage({ text: 'Hello' })
    unsubscribe()
    resolveSend(acceptedInput('input-1', 'Hello'))
    await send
    expect(session.getData().localInputs).toMatchObject([{ agentInputID: 'input-1' }])

    const stop = session.subscribe(() => undefined)
    try {
      const stream = await connection(1)
      stream.push({
        event: 'agent_input',
        data: userInputEvent({ input_idempotency_key: sentIdempotencyKey() }),
      })
      await waitForSnapshot(session, (state) => state.messages[0]?.id === 'input-event')
      expect(read(session).messages.flatMap(messageText)).toEqual(['Hello'])
      expect(read(session).error).toBeUndefined()
      expect(session.getData().localInputs).toEqual([])
      expect(transport.createAgentInput).toHaveBeenCalledOnce()
    } finally {
      stop()
    }
  })

  it('uses backlog confirmation when the event stream fails during the grace period', async () => {
    vi.useFakeTimers()
    transport.createAgentInput.mockRejectedValueOnce(new Error('response lost'))
    const queryClient = new QueryClient()
    const invalidate = vi.spyOn(queryClient, 'invalidateQueries').mockResolvedValue()
    const session = startSession([], client(), queryClient)
    const stream = await connection(0)

    try {
      const send = session.sendMessage({ text: 'Hello' })
      const settled = expect(send).resolves.toBeUndefined()
      const key = sentIdempotencyKey()
      await vi.advanceTimersByTimeAsync(0)
      expect(invalidate).toHaveBeenCalled()

      stream.fail(
        new AgentEventStreamError({
          kind: 'api',
          code: 'internal_error',
          message: 'event projection failed',
        }),
      )
      await vi.advanceTimersByTimeAsync(0)
      expect(read(session).error?.message).toBe('event projection failed')

      session.confirmBacklogInputs([
        { ...acceptedInput('input-1', 'Hello').data.agent_input, input_idempotency_key: key },
      ])
      await vi.advanceTimersByTimeAsync(1)

      await settled
      expect(session.getData().localInputs).toMatchObject([{ agentInputID: 'input-1' }])
    } finally {
      session.disconnect()
      vi.useRealTimers()
    }
  })

  it('resolves a send whose echo landed before its response failed, without an error', async () => {
    let rejectSend!: (reason: Error) => void
    transport.createAgentInput.mockImplementation(
      () => new Promise((_resolve, reject) => (rejectSend = reject)),
    )
    const session = startSession()
    await connection(0)
    const stream = await connection(0)

    const send = session.sendMessage({ text: 'Hello' })
    stream.push({
      event: 'agent_input',
      data: userInputEvent({ input_idempotency_key: sentIdempotencyKey() }),
    })
    await waitForSnapshot(session, (state) => state.messages.some((m) => m.id === 'input-event'))

    rejectSend(new Error('response lost'))
    await expect(send).resolves.toBeUndefined()
    const settled = read(session)
    expect(settled.error).toBeUndefined()
    expect(settled.status).not.toBe('error')
    expect(settled.messages.filter((message) => message.role === 'user')).toHaveLength(1)
    session.disconnect()
  })

  it('clears a send error when its durable echo arrives after the confirmation grace', async () => {
    vi.useFakeTimers()
    transport.createAgentInput.mockRejectedValue(new Error('response lost'))
    const session = startSession()
    const stream = await connection(0)

    try {
      const send = session.sendMessage({ text: 'Hello' })
      const key = sentIdempotencyKey()
      const rejected = expect(send).rejects.toThrow('response lost')
      await vi.advanceTimersByTimeAsync(1)
      await rejected
      expect(read(session).status).toBe('error')

      stream.push({
        event: 'agent_input',
        data: userInputEvent({ input_idempotency_key: key }),
      })
      const recovered = await waitForSnapshot(session, (state) => state.error == null)

      expect(recovered.status).not.toBe('error')
      expect(recovered.messages.filter((message) => message.role === 'user')).toHaveLength(1)
    } finally {
      session.disconnect()
      vi.useRealTimers()
    }
  })

  it('uses backlog correlation to confirm a send whose response was lost', async () => {
    transport.createAgentInput.mockRejectedValue(new Error('response lost'))
    const session = startSession()
    await connection(0)
    const attachment = {
      data: 'aGk=',
      mediaType: 'text/plain' as const,
      filename: 'notes.txt',
      sizeBytes: 2,
    }

    const send = session.sendMessage({ text: 'Hello', attachments: [attachment] }, 'backlog')
    const key = sentIdempotencyKey()
    expect(session.getData().localInputs[0]?.attachments).toEqual([attachment])

    session.confirmBacklogInputs([
      {
        id: 'input-1',
        agent_id: 'agent',
        state: 'received',
        delivery_mode: 'queued',
        input_kind: 'content',
        input_idempotency_key: key,
        content_blocks: [{ type: 'text', text: 'Hello' }],
        queued_at: '2026-07-14T00:00:00Z',
      },
    ])
    await send
    expect(read(session).error).toBeUndefined()
    expect(session.getData().localInputs).toMatchObject([
      { agentInputID: 'input-1', attachmentCount: 1 },
    ])
    expect(session.getData().localInputs[0]?.attachments).toBeUndefined()
    session.disconnect()
  })

  it('optimistically dismisses local backlog inputs and restores them on rollback', async () => {
    const queryClient = new QueryClient()
    const sessionClient = client()
    const session = startSession([], sessionClient, queryClient)
    await connection(0)
    await session.sendMessage({ text: 'Hello' })

    const rollback = session.beginBacklogInputCancellation(['input-1'])
    expect(session.getData().localInputs).toEqual([])

    rollback()
    expect(session.getData().localInputs).toMatchObject([{ agentInputID: 'input-1' }])
    session.disconnect()
  })

  it('compares failed attachment retries by their wire payload', async () => {
    transport.createAgentInput
      .mockRejectedValueOnce(new Error('response lost'))
      .mockRejectedValueOnce(new Error('response lost'))
    const session = startSession()
    await connection(0)
    const first = {
      data: 'b25l',
      mediaType: 'text/plain' as const,
      filename: 'notes.txt',
      sizeBytes: 3,
    }
    const resized = { ...first, sizeBytes: 4 }
    const changed = { ...resized, data: 'dHdv' }

    await expect(session.sendMessage({ text: 'Review', attachments: [first] })).rejects.toThrow(
      'response lost',
    )
    await expect(session.sendMessage({ text: 'Review', attachments: [resized] })).rejects.toThrow(
      'response lost',
    )
    expect(sentIdempotencyKey(1)).toBe(sentIdempotencyKey(0))

    await session.sendMessage({ text: 'Review', attachments: [changed] })
    expect(sentIdempotencyKey(2)).not.toBe(sentIdempotencyKey(1))
    session.disconnect()
  })
})
