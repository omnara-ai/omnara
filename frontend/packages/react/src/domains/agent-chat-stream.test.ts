import { type Actor, AgentEventStreamError } from '@omnara/sdk'
import {
  getActorQueryKey,
  getAgentUsageQueryKey,
  getTurnTraceQueryKey,
  listBudgetsQueryKey,
} from '@omnara/sdk/tanstack'
import { InfiniteQueryObserver, QueryClient, QueryObserver } from '@tanstack/react-query'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { z } from 'zod'

import { agentChatHistoryQueryKey } from './agent-chat-history'
import {
  chatTransport,
  client,
  connection,
  controlEvent,
  delta,
  event,
  messageText,
  read,
  resetChatTestHarness,
  scope,
  startSession,
  toolCallBlock,
  toolResultEvent,
  userInputEvent,
  waitForSnapshot,
} from './agent-chat-test-support'
import { agentTurnsQueryKey } from './agent-traces'

const transport = chatTransport()

function actor(id: string, providerUserId: string): Actor {
  return {
    id,
    org_id: 'org',
    project_id: 'project',
    provider: 'omnara',
    provider_user_id: providerUserId,
    metadata: {},
    created_at: '2026-07-14T00:00:00Z',
    updated_at: '2026-07-14T00:00:00Z',
  }
}

describe('AgentChatSession streaming', () => {
  beforeEach(resetChatTestHarness)

  it('streams accepted deltas as a live preview and swaps to the durable output', async () => {
    const session = startSession()
    await connection(0)
    const stream = await connection(0)

    stream.push({ event: 'agent_input', data: userInputEvent() })
    stream.push({
      event: 'model_output_delta',
      data: delta(1, { kind: 'block_start', block_index: 0, block: { kind: 'text' } }),
    })
    stream.push({
      event: 'model_output_delta',
      data: delta(2, { kind: 'text_delta', block_index: 0, delta: 'Hello ' }),
    })
    stream.push({
      event: 'model_output_delta',
      data: delta(3, { kind: 'text_delta', block_index: 0, delta: 'world' }),
    })
    const streaming = await waitForSnapshot(
      session,
      (s) => messageText(s.messages.at(-1))[0] === 'Hello world',
    )
    expect(streaming.status).toBe('streaming')
    expect(streaming.messages.at(-1)?.id).toBe('turn:turn')

    stream.push({
      event: 'model_output',
      data: event({
        model_call_context_id: 'mcc',
        sequence: 12,
        content_blocks: [{ type: 'text', text: 'Hello world' }],
      }),
    })
    const finished = await waitForSnapshot(session, (s) => s.status === 'ready')
    expect(messageText(finished.messages.at(-1))).toEqual(['Hello world'])
    session.disconnect()
  })

  it('drops a failed model attempt preview while recovery continues', async () => {
    const session = startSession()
    const stream = await connection(0)

    stream.push({ event: 'agent_input', data: userInputEvent() })
    stream.push({
      event: 'model_output_delta',
      data: delta(
        1,
        { kind: 'block_start', block_index: 0, block: { kind: 'text' } },
        { model_call_context_id: 'failed-call' },
      ),
    })
    stream.push({
      event: 'model_output_delta',
      data: delta(
        2,
        { kind: 'text_delta', block_index: 0, delta: 'Partial' },
        { model_call_context_id: 'failed-call' },
      ),
    })
    await waitForSnapshot(session, (state) => messageText(state.messages.at(-1))[0] === 'Partial')

    stream.push({
      event: 'model_output_delta',
      data: delta(
        3,
        { kind: 'error', error: { message: 'model call failed' } },
        { model_call_context_id: 'failed-call' },
      ),
    })
    const retrying = await waitForSnapshot(
      session,
      (state) =>
        state.status === 'streaming' &&
        !state.messages.some((message) => message.id === 'turn:turn'),
    )
    expect(retrying.error).toBeUndefined()

    stream.push({
      event: 'model_output',
      data: event({
        model_call_context_id: 'recovered-call',
        sequence: 12,
        content_blocks: [{ type: 'text', text: 'Recovered' }],
      }),
    })
    const recovered = await waitForSnapshot(session, (state) => state.status === 'ready')
    expect(recovered.error).toBeUndefined()
    expect(messageText(recovered.messages.at(-1))).toEqual(['Recovered'])
    session.disconnect()
  })

  it('drops late deltas after the durable output completed the call', async () => {
    const session = startSession()
    await connection(0)
    const stream = await connection(0)

    stream.push({ event: 'agent_input', data: userInputEvent() })
    stream.push({
      event: 'model_output',
      data: event({
        model_call_context_id: 'mcc',
        sequence: 12,
        content_blocks: [toolCallBlock()],
      }),
    })
    stream.push({
      event: 'model_output_delta',
      data: delta(1, { kind: 'text_delta', block_index: 0, delta: 'stale' }),
    })
    stream.push({
      event: 'tool_result',
      data: toolResultEvent({
        sequence: 13,
        tool_call_id: 'call',
        content_blocks: [{ type: 'text', text: '/workspace' }],
      }),
    })
    const toolDone = await waitForSnapshot(session, (s) =>
      s.messages
        .flatMap((message) => message.parts)
        .some((part) => part.type === 'dynamic-tool' && part.state === 'output-available'),
    )
    expect(toolDone.messages.flatMap(messageText)).not.toContain('stale')
    stream.push({
      event: 'model_output',
      data: event({ sequence: 14, content_blocks: [{ type: 'text', text: 'Done' }] }),
    })
    const finished = await waitForSnapshot(
      session,
      (s) => s.status === 'ready' && messageText(s.messages.at(-1)).includes('Done'),
    )

    expect(messageText(finished.messages.at(-1))).toEqual(['Done'])
    session.disconnect()
  })

  it('settles cutoff text without completing recovery or discarding successor deltas', async () => {
    const session = startSession()
    const stream = await connection(0)
    stream.push({ event: 'agent_input', data: userInputEvent() })
    stream.push({
      event: 'model_output_delta',
      data: delta(1, {
        kind: 'block_start',
        block_index: 0,
        block: { kind: 'text' },
      }),
    })
    stream.push({
      event: 'model_output_delta',
      data: delta(2, { kind: 'text_delta', block_index: 0, delta: 'Provisional text' }),
    })
    await waitForSnapshot(session, (s) =>
      s.messages.flatMap(messageText).includes('Provisional text'),
    )
    // Successor frames may arrive before the preceding durable event.
    stream.push({
      event: 'model_output_delta',
      data: delta(
        1,
        {
          kind: 'block_start',
          block_index: 0,
          block: { kind: 'text' },
        },
        { model_call_context_id: 'successor' },
      ),
    })
    stream.push({
      event: 'model_output_delta',
      data: delta(
        2,
        {
          kind: 'text_delta',
          block_index: 0,
          delta: 'Continuing the answer',
        },
        { model_call_context_id: 'successor' },
      ),
    })
    stream.push({
      event: 'model_output',
      data: event({
        sequence: 12,
        stop_reason: 'max_tokens',
        content_blocks: [{ type: 'text', text: 'Partial output.' }],
      }),
    })
    stream.push({
      event: 'model_output_delta',
      data: delta(3, {
        kind: 'text_delta',
        block_index: 0,
        delta: 'stale text',
      }),
    })
    const recovering = await waitForSnapshot(
      session,
      (s) =>
        s.messages.flatMap(messageText).includes('Continuing the answer') &&
        s.messages.flatMap(messageText).includes('Partial output.'),
    )
    expect(recovering.status).toBe('streaming')
    expect(recovering.messages.flatMap(messageText).join(' ')).not.toMatch(/Provisional|stale/)
    stream.connectionState({
      state: 'reconnecting',
      attempt: 1,
      delayMs: 1,
      error: new AgentEventStreamError({ kind: 'transport', message: 'disconnected' }),
    })
    expect(read(session).status).toBe('streaming')
    expect(read(session).messages.flatMap(messageText)).not.toContain('Continuing the answer')
    stream.connectionState({ state: 'connected', reconnected: true })
    stream.push({
      event: 'model_output',
      data: event({
        sequence: 13,
        model_call_context_id: 'successor',
        stop_reason: 'end_turn',
        content_blocks: [{ type: 'text', text: 'Done.' }],
      }),
    })
    await waitForSnapshot(session, (s) => s.status === 'ready')
    session.disconnect()
  })

  it('streams a tool call under its shared public id and applies the result', async () => {
    const session = startSession()
    await connection(0)
    const stream = await connection(0)

    stream.push({ event: 'agent_input', data: userInputEvent() })
    stream.push({
      event: 'model_output_delta',
      data: delta(1, {
        kind: 'block_start',
        block_index: 0,
        block: { kind: 'tool_use', tool_call_id: 'public-call', tool_name: 'shell' },
      }),
    })
    stream.push({
      event: 'model_output_delta',
      data: delta(2, { kind: 'tool_arguments_delta', block_index: 0, delta: '{"command":"pwd"}' }),
    })
    const streaming = await waitForSnapshot(
      session,
      (s) =>
        s.messages
          .at(-1)
          ?.parts.some(
            (part) => part.type === 'dynamic-tool' && part.state === 'input-streaming',
          ) === true,
    )
    expect(streaming.messages.at(-1)?.parts.at(-1)).toMatchObject({
      type: 'dynamic-tool',
      toolCallId: 'public-call',
      toolName: 'shell',
      input: { command: 'pwd' },
    })

    stream.push({
      event: 'model_output',
      data: event({
        model_call_context_id: 'mcc',
        sequence: 12,
        content_blocks: [toolCallBlock('public-call')],
      }),
    })
    stream.push({
      event: 'tool_result',
      data: toolResultEvent({
        sequence: 13,
        tool_call_id: 'public-call',
        content_blocks: [{ type: 'text', text: '/workspace' }],
      }),
    })
    stream.push({
      event: 'model_output',
      data: event({ sequence: 14, content_blocks: [{ type: 'text', text: 'Done' }] }),
    })
    const finished = await waitForSnapshot(session, (s) => s.status === 'ready')

    const toolParts = finished.messages.at(-1)?.parts.filter((part) => part.type === 'dynamic-tool')
    expect(toolParts).toHaveLength(1)
    expect(toolParts?.[0]).toMatchObject({
      toolCallId: 'public-call',
      state: 'output-available',
      output: { contentBlocks: [{ type: 'text', text: '/workspace' }] },
    })
    session.disconnect()
  })

  it('shows an ephemeral thinking placeholder for an empty thinking block', async () => {
    const session = startSession()
    await connection(0)
    const stream = await connection(0)

    stream.push({ event: 'agent_input', data: userInputEvent() })
    stream.push({
      event: 'model_output_delta',
      data: delta(1, { kind: 'block_start', block_index: 0, block: { kind: 'thinking' } }),
    })
    const thinking = await waitForSnapshot(
      session,
      (s) =>
        s.messages
          .at(-1)
          ?.parts.some((part) => part.type === 'data-thinking' && part.data.active) === true,
    )
    expect(thinking.status).toBe('streaming')

    stream.push({
      event: 'model_output_delta',
      data: delta(2, { kind: 'block_stop', block_index: 0 }),
    })
    stream.push({
      event: 'model_output',
      data: event({
        model_call_context_id: 'mcc',
        sequence: 12,
        content_blocks: [{ type: 'text', text: 'Done' }],
      }),
    })
    const finished = await waitForSnapshot(session, (s) => s.status === 'ready')

    const assistant = finished.messages.at(-1)
    expect(assistant?.parts.some((part) => part.type === 'data-thinking')).toBe(false)
    expect(assistant?.parts.some((part) => part.type === 'reasoning')).toBe(false)
    expect(messageText(assistant)).toEqual(['Done'])
    session.disconnect()
  })

  it('streams deltas for turns started elsewhere into their own message', async () => {
    const session = startSession()
    await connection(0)
    const stream = await connection(0)

    stream.push({
      event: 'model_output_delta',
      data: delta(
        1,
        { kind: 'text_delta', block_index: 0, delta: 'External update' },
        { turn_id: 'external-turn' },
      ),
    })
    const snapshot = await waitForSnapshot(session, (s) => s.messages.length === 1)

    expect(snapshot.messages[0]).toMatchObject({ id: 'turn:external-turn', role: 'assistant' })
    expect(messageText(snapshot.messages[0])).toEqual(['External update'])
    session.disconnect()
  })

  it('ends the turn when a control event lands', async () => {
    const session = startSession()
    await connection(0)
    const stream = await connection(0)

    stream.push({ event: 'agent_input', data: userInputEvent() })
    stream.push({
      event: 'model_output_delta',
      data: delta(1, { kind: 'text_delta', block_index: 0, delta: 'Working' }),
    })
    await waitForSnapshot(session, (s) => s.status === 'streaming')

    stream.push({
      event: 'agent_input',
      data: controlEvent({ sequence: 12 }),
    })
    const finished = await waitForSnapshot(session, (s) => s.status === 'ready')
    expect(finished.messages.some((message) => message.id === 'turn:turn')).toBe(false)
    session.disconnect()
  })

  it('settles to ready when canceled tool results trail the control event', async () => {
    const session = startSession()
    await connection(0)
    const stream = await connection(0)

    stream.push({ event: 'agent_input', data: userInputEvent() })
    stream.push({
      event: 'model_output',
      data: event({
        sequence: 12,
        content_blocks: [toolCallBlock()],
      }),
    })
    await waitForSnapshot(session, (s) => s.status === 'streaming')

    stream.push({
      event: 'agent_input',
      data: controlEvent({ sequence: 13 }),
    })
    stream.push({
      event: 'tool_result',
      data: toolResultEvent({
        sequence: 14,
        tool_call_id: 'call',
        outcome: 'canceled',
        content_blocks: [{ type: 'text', text: 'canceled' }],
      }),
    })
    const finished = await waitForSnapshot(session, (s) => s.status === 'ready')
    expect(finished.status).toBe('ready')
    session.disconnect()
  })

  it('invalidates the interactions query when tool activity streams', async () => {
    const queryClient = new QueryClient()
    const invalidate = vi.spyOn(queryClient, 'invalidateQueries').mockResolvedValue()
    const session = startSession([], client(), queryClient)
    const stream = await connection(0)

    stream.push({ event: 'agent_input', data: userInputEvent() })
    await waitForSnapshot(session, (s) => s.status === 'streaming')
    await vi.waitFor(() => {
      expect(invalidate).toHaveBeenCalledTimes(1)
    })
    expect(invalidate).toHaveBeenCalledWith({
      queryKey: [expect.objectContaining({ _id: 'listQueuedBacklogInputs' })],
    })
    invalidate.mockClear()

    stream.push({
      event: 'model_output',
      data: event({
        sequence: 12,
        content_blocks: [toolCallBlock()],
      }),
    })
    await vi.waitFor(() => {
      expect(invalidate).toHaveBeenCalledTimes(1)
    })

    stream.push({
      event: 'tool_result',
      data: toolResultEvent({
        sequence: 13,
        tool_call_id: 'call',
        content_blocks: [{ type: 'text', text: '/workspace' }],
      }),
    })
    await vi.waitFor(() => {
      expect(invalidate).toHaveBeenCalledTimes(2)
    })

    stream.push({
      event: 'agent_input',
      data: controlEvent({ sequence: 14 }),
    })
    await vi.waitFor(() => {
      expect(invalidate).toHaveBeenCalledTimes(5)
    })
    expect(invalidate.mock.calls.some(([filters]) => filters?.predicate !== undefined)).toBe(true)
    session.disconnect()
  })

  it('refreshes agent usage and budgets when a turn finishes', async () => {
    const queryClient = new QueryClient()
    const sessionClient = client()
    const usageKey = getAgentUsageQueryKey({
      client: sessionClient,
      path: { orgID: 'org', projectID: 'project', agentID: 'agent' },
    })
    const budgetsKey = listBudgetsQueryKey({
      client: sessionClient,
      path: { orgID: 'org' },
      query: { scope_type: 'agent', project_id: 'project', agent_id: 'agent' },
    })
    queryClient.getQueryCache().build(queryClient, { queryKey: usageKey })
    queryClient.getQueryCache().build(queryClient, { queryKey: budgetsKey })
    const session = startSession([], sessionClient, queryClient)
    const stream = await connection(0)

    stream.push({ event: 'model_output', data: event() })
    await vi.waitFor(() => {
      expect(queryClient.getQueryState(usageKey)?.isInvalidated).toBe(true)
      expect(queryClient.getQueryState(budgetsKey)?.isInvalidated).toBe(true)
    })
    session.disconnect()
  })

  it('invalidates the agent list once a spawn completes or a subagent sends input', async () => {
    const queryClient = new QueryClient()
    const sessionClient = client()
    const invalidate = vi.spyOn(queryClient, 'invalidateQueries').mockResolvedValue()
    const actorPath = { orgID: 'org', projectID: 'project' }
    queryClient.setQueryData(
      getActorQueryKey({ path: { ...actorPath, actorID: 'actor-user' }, client: sessionClient }),
      actor('actor-user', 'user-1'),
    )
    queryClient.setQueryData(
      getActorQueryKey({ path: { ...actorPath, actorID: 'actor-child' }, client: sessionClient }),
      actor('actor-child', 'agt_child'),
    )
    const historicSpawn = event({
      id: 'historic-spawn',
      sequence: 8,
      content_blocks: [{ ...toolCallBlock('historic'), name: 'spawn_agent' }],
    })
    queryClient.setQueryData(agentChatHistoryQueryKey(scope), {
      pages: [{ data: [historicSpawn], next_before_sequence: null }],
      pageParams: [0],
    })
    const session = startSession([historicSpawn], sessionClient, queryClient)
    const stream = await connection(0)
    const queryKeyEntry = z.object({ _id: z.string() })
    const agentListCalls = () =>
      invalidate.mock.calls.filter(
        ([filters]) => queryKeyEntry.safeParse(filters?.queryKey?.[0]).data?._id === 'listAgents',
      )

    stream.push({ event: 'agent_input', data: userInputEvent({ actor_id: 'actor-user' }) })
    stream.push({
      event: 'model_output',
      data: event({
        sequence: 12,
        content_blocks: [
          { ...toolCallBlock(), name: 'spawn_agent', tool_type: 'custom' },
          { ...toolCallBlock('spawn'), name: 'spawn_agent' },
        ],
      }),
    })
    stream.push({
      event: 'tool_result',
      data: toolResultEvent({ sequence: 13, tool_call_id: 'call', content_blocks: [] }),
    })
    await vi.waitFor(() => {
      expect(invalidate).toHaveBeenCalledTimes(3)
    })
    expect(agentListCalls()).toHaveLength(0)

    stream.push({
      event: 'tool_result',
      data: toolResultEvent({ sequence: 14, tool_call_id: 'spawn', content_blocks: [] }),
    })
    await vi.waitFor(() => {
      expect(agentListCalls()).toHaveLength(1)
    })

    stream.push({
      event: 'agent_input',
      data: userInputEvent({ id: 'child-input', actor_id: 'actor-child', sequence: 15 }),
    })
    await vi.waitFor(() => {
      expect(agentListCalls()).toHaveLength(2)
    })

    stream.push({
      event: 'tool_result',
      data: toolResultEvent({ sequence: 16, tool_call_id: 'historic', content_blocks: [] }),
    })
    await vi.waitFor(() => {
      expect(agentListCalls()).toHaveLength(3)
    })
    session.disconnect()
  })

  it('clears connection-scoped previews and accepts recovered durable output', async () => {
    const queryClient = new QueryClient()
    const invalidate = vi.spyOn(queryClient, 'invalidateQueries')
    const sessionClient = client()
    const session = startSession([], sessionClient, queryClient)
    const stream = await connection(0)

    stream.push({ event: 'agent_input', data: userInputEvent() })
    stream.push({
      event: 'model_output_delta',
      data: delta(1, { kind: 'text_delta', block_index: 0, delta: 'Partial' }),
    })
    await waitForSnapshot(session, (s) => messageText(s.messages.at(-1))[0] === 'Partial')

    stream.connectionState({
      state: 'reconnecting',
      attempt: 1,
      delayMs: 100,
      error: new AgentEventStreamError({
        kind: 'transport',
        message: 'disconnected',
      }),
    })
    await vi.waitFor(() => {
      expect(read(session).messages.flatMap((message) => messageText(message))).not.toContain(
        'Partial',
      )
    })
    const otherTurn = getTurnTraceQueryKey({
      client: sessionClient,
      path: { ...scope, turnID: 'earlier-turn' },
    })
    queryClient.setQueryData(otherTurn, { resourceSpans: [] })
    stream.connectionState({ state: 'connected', reconnected: true })
    await vi.waitFor(() => {
      expect(queryClient.getQueryState(otherTurn)?.isInvalidated).toBe(true)
    })
    expect(invalidate).toHaveBeenCalledWith({
      queryKey: [expect.objectContaining({ _id: 'listToolCalls', _infinite: true })],
    })

    stream.push({
      event: 'model_output',
      data: event({ sequence: 12, content_blocks: [{ type: 'text', text: 'Done' }] }),
    })
    const finished = await waitForSnapshot(session, (s) => s.status === 'ready')
    expect(messageText(finished.messages.at(-1))).toEqual(['Done'])
    expect(transport.openAgentEventStream).toHaveBeenCalledTimes(1)
    session.disconnect()
  })

  it('surfaces a fatal stream response', async () => {
    const queryClient = new QueryClient()
    const sessionClient = client()
    const key = getTurnTraceQueryKey({ client: sessionClient, path: { ...scope, turnID: 'turn' } })
    queryClient.setQueryData(key, { resourceSpans: [] })
    const session = startSession([], sessionClient, queryClient)
    const stream = await connection(0)
    stream.push({ event: 'agent_input', data: userInputEvent() })
    stream.fail(
      new AgentEventStreamError({
        kind: 'http',
        message: 'Agent event stream request failed with HTTP 401',
        status: 401,
      }),
    )
    const snapshot = await waitForSnapshot(session, (s) => s.status === 'error')

    expect(snapshot.error?.message).toBe('Agent event stream request failed with HTTP 401')
    expect(transport.openAgentEventStream).toHaveBeenCalledTimes(1)
    await vi.waitFor(() => {
      expect(queryClient.getQueryState(key)?.isInvalidated).toBe(true)
    })
    session.disconnect()
  })

  it('reopens the stream from the last cursor on reconnect', async () => {
    const session = startSession()
    const stream = await connection(0)
    stream.fail(
      new AgentEventStreamError({
        kind: 'http',
        message: 'Agent event stream request failed with HTTP 401',
        status: 401,
      }),
    )
    await waitForSnapshot(session, (s) => s.status === 'error')

    expect(session.getData().streamError?.message).toBe(
      'Agent event stream request failed with HTTP 401',
    )
    session.reconnect()

    expect(read(session).error).toBeUndefined()
    expect(session.getData().streamError).toBeUndefined()
    const reopened = await connection(1)
    reopened.push({ event: 'agent_input', data: userInputEvent() })
    await waitForSnapshot(session, (s) => s.messages.length === 1)
    expect(transport.openAgentEventStream).toHaveBeenLastCalledWith(
      expect.objectContaining({ query: { after_sequence: 0, stream_deltas: true } }),
    )
    session.disconnect()
  })

  it.each(['initial', 'cached'])(
    'finishes a slow %s trace and refreshes once for newer events',
    async (phase) => {
      vi.useFakeTimers()
      const queryClient = new QueryClient({
        defaultOptions: { queries: { staleTime: 30_000, retry: false } },
      })
      const sessionClient = client()
      const session = startSession([], sessionClient, queryClient)
      const stream = await connection(0)
      const requests: AbortSignal[] = []
      let latest = 0
      const trace = new QueryObserver(queryClient, {
        queryKey: getTurnTraceQueryKey({
          client: sessionClient,
          path: { ...scope, turnID: 'turn' },
        }),
        initialData: phase === 'cached' ? 0 : undefined,
        queryFn: async ({ signal }) => {
          requests.push(signal)
          const snapshot = latest
          await new Promise((resolve) => setTimeout(resolve, 800))
          return snapshot
        },
      })
      const unsubscribe = trace.subscribe(vi.fn())
      const turns = new QueryObserver(queryClient, {
        queryKey: agentTurnsQueryKey(scope),
        initialData: 0,
        queryFn: () => latest,
      })
      const stopTurns = turns.subscribe(vi.fn())
      try {
        latest = 1
        stream.push({ event: 'agent_input', data: userInputEvent() })
        stream.push({ event: 'model_output', data: event({ sequence: 12 }) })
        await vi.advanceTimersByTimeAsync(250)
        expect(turns.getCurrentResult().data).toBe(1)

        for (const sequence of [13, 14]) {
          latest++
          stream.push({ event: 'model_output', data: event({ sequence }) })
          await vi.advanceTimersByTimeAsync(250)
        }
        expect(requests).toHaveLength(1)
        expect(requests[0]?.aborted).toBe(false)
        latest++
        stream.push({ event: 'model_output', data: event({ sequence: 15 }) })
        await vi.advanceTimersByTimeAsync(300)
        expect(trace.getCurrentResult().data).toBe(phase === 'cached' ? 1 : 0)
        expect(requests).toHaveLength(2)
        await vi.advanceTimersByTimeAsync(1_000)
        expect(trace.getCurrentResult().data).toBe(4)
        expect(requests).toHaveLength(2)
        expect(turns.getCurrentResult().data).toBe(1)
      } finally {
        session.disconnect()
        unsubscribe()
        stopTurns()
        vi.useRealTimers()
      }
    },
  )

  it('finishes loading older turns before refreshing the newest page on reconnect', async () => {
    vi.useFakeTimers()
    const queryClient = new QueryClient()
    const session = startSession([], client(), queryClient)
    const stream = await connection(0)
    const turns = new InfiniteQueryObserver(queryClient, {
      queryKey: agentTurnsQueryKey(scope),
      staleTime: 30_000,
      initialPageParam: 0,
      initialData: { pages: [2], pageParams: [0] },
      getNextPageParam: (last) => last - 1,
      queryFn: async ({ pageParam }) => {
        await new Promise((resolve) => setTimeout(resolve, 500))
        return pageParam || 3
      },
    })
    const unsubscribe = turns.subscribe(vi.fn())
    try {
      void turns.fetchNextPage()
      stream.connectionState({ state: 'connected', reconnected: true })
      await vi.advanceTimersByTimeAsync(500)
      expect(turns.getCurrentResult().data?.pages).toEqual([2, 1])
      await vi.advanceTimersByTimeAsync(1_000)
      expect(turns.getCurrentResult().data?.pages).toEqual([3, 2])
    } finally {
      session.disconnect()
      unsubscribe()
      vi.useRealTimers()
    }
  })
})
