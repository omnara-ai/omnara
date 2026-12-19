import { type Actor, AgentEventStreamError, type ListAgentSubagentsResponse } from '@omnara/sdk'
import {
  getActorQueryKey,
  getAgentUsageQueryKey,
  listAgentSubagentsInfiniteOptions,
  listBudgetsQueryKey,
} from '@omnara/sdk/tanstack'
import { InfiniteQueryObserver, QueryClient } from '@tanstack/react-query'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { z } from 'zod'

import { agentChatHistoryQueryKey } from './agent-chat-history'
import {
  chatTransport,
  client,
  connection,
  controlEvent,
  createChatTestSession,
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
import { cursorPaginated } from './pagination'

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

  it('resumes from the durable cursor without retaining a partial preview across subscriptions', async () => {
    const session = createChatTestSession()
    session.start(0)
    const unsubscribe = session.subscribe(() => undefined)
    const first = await connection(0)
    first.push({ event: 'agent_input', data: userInputEvent() })
    first.push({
      event: 'model_output_delta',
      data: delta(1, { kind: 'block_start', block_index: 0, block: { kind: 'text' } }),
    })
    first.push({
      event: 'model_output_delta',
      data: delta(2, { kind: 'text_delta', block_index: 0, delta: 'Partial preview' }),
    })
    await waitForSnapshot(session, (state) =>
      state.messages.flatMap(messageText).includes('Partial preview'),
    )
    unsubscribe()
    expect(transport.openAgentEventStream.mock.calls[0]?.[0].signal?.aborted).toBe(true)
    expect(session.getData().deltas).toEqual([])
    const stop = session.subscribe(() => undefined)
    try {
      const resumed = await connection(1)
      expect(transport.openAgentEventStream.mock.calls[1]?.[0].query?.after_sequence).toBe(11)
      first.fail(new Error('late failure from closed stream'))
      resumed.push({
        event: 'model_output',
        data: event({ sequence: 12, content_blocks: [{ type: 'text', text: 'Complete answer' }] }),
      })
      await waitForSnapshot(session, (state) => state.status === 'ready')
      expect(read(session).messages.flatMap(messageText)).toEqual(['Hello', 'Complete answer'])
      expect(read(session).error).toBeUndefined()
      expect(transport.openAgentEventStream.mock.calls[1]?.[0].signal?.aborted).toBe(false)
    } finally {
      stop()
    }
  })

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

  it('invalidates agent lists once a spawn, message, or stop completes or a subagent sends input', async () => {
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

    stream.push({
      event: 'model_output',
      data: event({
        id: 'manage-subagents',
        sequence: 17,
        content_blocks: [
          { ...toolCallBlock('message'), name: 'send_agent_message' },
          { ...toolCallBlock('stop'), name: 'stop_agent' },
        ],
      }),
    })
    for (const [sequence, toolCallID] of [
      [18, 'message'],
      [19, 'stop'],
    ] as const) {
      stream.push({
        event: 'tool_result',
        data: toolResultEvent({ sequence, tool_call_id: toolCallID, content_blocks: [] }),
      })
    }
    await vi.waitFor(() => {
      expect(agentListCalls()).toHaveLength(5)
    })
    session.disconnect()
  })

  it('queues a follow-up subagent fetch when spawn_agent lands during an in-flight empty initial load', async () => {
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const sessionClient = client()
    const baseOptions = cursorPaginated(
      listAgentSubagentsInfiniteOptions({
        path: { orgID: scope.orgID, projectID: scope.projectID, agentID: scope.agentID },
        query: { limit: 20 },
        client: sessionClient,
      }),
    )
    let releaseInitial: (() => void) | undefined
    let requests = 0
    const spawned = {
      id: `agt_${'s'.repeat(26)}`,
      project_id: scope.projectID,
      parent_agent_id: scope.agentID,
      name: 'Spawned',
      state: 'active' as const,
      has_subagents: false,
      activity: {
        state: 'running' as const,
        last_activity_at: '2026-07-14T00:00:00Z',
        open_interactions: { question_count: 0, permission_request_count: 0 },
        running_processes: { count: 0, process_ids: [] },
        working_subagents: { count: 0, agent_ids: [] },
      },
      created_at: '2026-07-14T00:00:00Z',
      updated_at: '2026-07-14T00:00:00Z',
    }
    const observer = new InfiniteQueryObserver(queryClient, {
      ...baseOptions,
      staleTime: 0,
      queryFn: (): Promise<ListAgentSubagentsResponse> => {
        requests += 1
        if (requests === 1) {
          return new Promise<ListAgentSubagentsResponse>((resolve) => {
            releaseInitial = () => {
              resolve({ data: [], next_cursor: null })
            }
          })
        }
        return Promise.resolve({ data: [spawned], next_cursor: null })
      },
    })
    const unsubscribe = observer.subscribe(() => undefined)
    try {
      await vi.waitFor(() => {
        expect(releaseInitial).toBeDefined()
      })
      const session = startSession([], sessionClient, queryClient)
      const stream = await connection(0)
      stream.push({
        event: 'model_output',
        data: event({
          sequence: 12,
          content_blocks: [{ ...toolCallBlock('spawn'), name: 'spawn_agent' }],
        }),
      })
      stream.push({
        event: 'tool_result',
        data: toolResultEvent({ sequence: 13, tool_call_id: 'spawn', content_blocks: [] }),
      })
      // Let invalidateSubagentList observe the in-flight query before the stale empty response lands.
      await new Promise((resolve) => setTimeout(resolve, 0))
      releaseInitial?.()

      await vi.waitFor(() => {
        expect(requests).toBe(2)
        expect(observer.getCurrentResult().data?.pages[0]?.data).toEqual([spawned])
      })
      session.disconnect()
    } finally {
      unsubscribe()
    }
  })

  it('clears connection-scoped previews and accepts recovered durable output', async () => {
    const queryClient = new QueryClient()
    const invalidate = vi.spyOn(queryClient, 'invalidateQueries')
    const session = startSession([], client(), queryClient)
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
    stream.connectionState({ state: 'connected', reconnected: true })
    await vi.waitFor(() => {
      expect(invalidate).toHaveBeenCalledWith({
        queryKey: [expect.objectContaining({ _id: 'listToolCalls', _infinite: true })],
      })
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
    const session = startSession()
    const stream = await connection(0)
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
})
