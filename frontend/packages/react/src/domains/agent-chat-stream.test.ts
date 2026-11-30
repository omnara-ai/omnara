import { type Actor, AgentEventStreamError } from '@omnara/sdk'
import {
  getActorQueryKey,
  getAgentUsageQueryKey,
  getTurnTraceQueryKey,
  listBudgetsQueryKey,
} from '@omnara/sdk/tanstack'
import { QueryClient } from '@tanstack/react-query'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { z } from 'zod'

import { AgentChatSession } from './agent-chat'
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

const toolCallRouting = {
  org_id: 'org',
  project_id: 'project',
  agent_id: 'agent',
  agent_profile_id: null,
  parent_agent_id: null,
  root_agent_id: 'agent',
}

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

  it('ignores deltas from a stream joined mid-call and renders the durable output', async () => {
    const session = startSession()
    await connection(0)
    const stream = await connection(0)

    stream.push({ event: 'agent_input', data: userInputEvent() })
    stream.push({
      event: 'model_output_delta',
      data: delta(5, { kind: 'text_delta', block_index: 0, delta: 'world' }),
    })
    stream.push({
      event: 'model_output',
      data: event({
        model_call_context_id: 'mcc',
        sequence: 12,
        content_blocks: [{ type: 'text', text: 'Hello world' }],
      }),
    })
    const finished = await waitForSnapshot(
      session,
      (s) => s.status === 'ready' && messageText(s.messages.at(-1))[0] === 'Hello world',
    )

    expect(messageText(finished.messages.at(-1))).toEqual(['Hello world'])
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

  it('replaces the thinking placeholder with streamed reasoning text', async () => {
    const session = startSession()
    await connection(0)
    const stream = await connection(0)

    stream.push({ event: 'agent_input', data: userInputEvent() })
    stream.push({
      event: 'model_output_delta',
      data: delta(1, { kind: 'block_start', block_index: 0, block: { kind: 'thinking' } }),
    })
    stream.push({
      event: 'model_output_delta',
      data: delta(2, { kind: 'thinking_delta', block_index: 0, delta: 'Planning' }),
    })
    const snapshot = await waitForSnapshot(
      session,
      (s) => s.messages.at(-1)?.parts.some((part) => part.type === 'reasoning') === true,
    )

    const assistant = snapshot.messages.at(-1)
    expect(assistant?.parts.some((part) => part.type === 'data-thinking')).toBe(false)
    expect(assistant?.parts.find((part) => part.type === 'reasoning')).toMatchObject({
      text: 'Planning',
    })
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

  it('refreshes interactions, and a program call command tool calls, on tool call update frames', async () => {
    const queryClient = new QueryClient()
    const invalidate = vi.spyOn(queryClient, 'invalidateQueries').mockResolvedValue()
    const session = startSession([], client(), queryClient)
    const stream = await connection(0)

    stream.push({
      event: 'tool_call_update',
      data: { ...toolCallRouting, tool_call_id: 'model-call', state: 'awaiting_permission' },
    })
    await vi.waitFor(() => {
      expect(invalidate).toHaveBeenCalledTimes(1)
    })
    expect(invalidate).toHaveBeenCalledWith({
      queryKey: [expect.objectContaining({ _id: 'listAgentInteractions' })],
    })

    stream.push({
      event: 'tool_call_update',
      data: {
        ...toolCallRouting,
        tool_call_id: 'program-call',
        parent_tool_call_id: 'command',
        state: 'awaiting_permission',
      },
    })
    await vi.waitFor(() => {
      expect(invalidate).toHaveBeenCalledTimes(3)
    })
    expect(invalidate).toHaveBeenLastCalledWith({
      queryKey: [
        expect.objectContaining({
          _id: 'listToolCalls',
          path: { orgID: 'org', projectID: 'project', agentID: 'agent' },
          query: { parent_tool_call_id: 'command', limit: 100 },
        }),
      ],
    })
    session.disconnect()
  })

  it('refreshes once for a burst of tool call update frames', async () => {
    const queryClient = new QueryClient()
    const invalidate = vi.spyOn(queryClient, 'invalidateQueries').mockResolvedValue()
    const session = startSession([], client(), queryClient)
    const stream = await connection(0)

    for (let call = 0; call < 20; call++) {
      stream.push({
        event: 'tool_call_update',
        data: {
          ...toolCallRouting,
          tool_call_id: `call-${call}`,
          parent_tool_call_id: 'command',
          state: 'completed',
        },
      })
    }
    await vi.waitFor(() => {
      expect(invalidate).toHaveBeenCalledTimes(4)
    })
    await new Promise((resolve) => setTimeout(resolve, 600))
    expect(invalidate).toHaveBeenCalledTimes(4)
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
        content_blocks: [toolCallBlock(), { ...toolCallBlock('spawn'), name: 'spawn_agent' }],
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
    const invalidationsBeforeReconnect = invalidate.mock.calls.length
    stream.connectionState({ state: 'connected', reconnected: true })
    await vi.waitFor(() => {
      expect(invalidate).toHaveBeenCalledTimes(invalidationsBeforeReconnect + 2)
    })
    expect(invalidate).toHaveBeenLastCalledWith({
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

  it('opens the continuous follower from the initial durable cursor', async () => {
    const session = startSession()
    await connection(0)
    expect(transport.openAgentEventStream).toHaveBeenCalledWith(
      expect.objectContaining({
        query: { after_sequence: 0, stream_deltas: true },
      }),
    )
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

  it('surfaces a terminal API stream error', async () => {
    const session = startSession()
    const stream = await connection(0)
    stream.fail(
      new AgentEventStreamError({
        kind: 'api',
        code: 'internal_error',
        message: 'event projection failed',
      }),
    )

    const snapshot = await waitForSnapshot(session, (state) => state.status === 'error')
    expect(snapshot.error?.message).toBe('event projection failed')
    expect(transport.openAgentEventStream).toHaveBeenCalledTimes(1)
    session.disconnect()
  })

  it('surfaces a stream contract violation without reconnecting', async () => {
    const session = startSession()
    const stream = await connection(0)
    stream.fail(
      new AgentEventStreamError({
        kind: 'contract',
        message: 'Agent event stream received data that does not match the API contract',
      }),
    )

    const snapshot = await waitForSnapshot(session, (state) => state.status === 'error')
    expect(snapshot.error?.message).toBe(
      'Agent event stream received data that does not match the API contract',
    )
    expect(transport.openAgentEventStream).toHaveBeenCalledTimes(1)
    session.disconnect()
  })

  it('coalesces trace and turn invalidations while a turn executes', async () => {
    const queryClient = new QueryClient()
    const sessionClient = client()
    const turnTraceKey = getTurnTraceQueryKey({
      client: sessionClient,
      path: { ...scope, turnID: 'turn' },
    })
    queryClient.setQueryData(agentTurnsQueryKey(scope), { pages: [], pageParams: [0] })
    queryClient.setQueryData(turnTraceKey, { resourceSpans: [] })
    const invalidate = vi.spyOn(queryClient, 'invalidateQueries').mockResolvedValue()

    const session = new AgentChatSession({
      client: sessionClient,
      queryClient,
      ...scope,
      traceInvalidationDelayMs: 25,
      transport,
    })
    const unsubscribe = session.subscribe(vi.fn())
    session.start(0)
    const stream = await connection(0)

    // Burst of events for one turn should coalesce into a single turns-list
    // invalidation and a single turn-trace invalidation.
    stream.push({ event: 'agent_input', data: userInputEvent() })
    stream.push({
      event: 'model_output',
      data: event({ sequence: 12, content_blocks: [toolCallBlock()] }),
    })
    stream.push({
      event: 'tool_result',
      data: toolResultEvent({
        sequence: 13,
        tool_call_id: 'call',
        content_blocks: [{ type: 'text', text: 'ok' }],
      }),
    })
    await waitForSnapshot(session, (s) => s.messages.length > 0)

    await vi.waitFor(() => {
      expect(invalidate).toHaveBeenCalledWith({ queryKey: agentTurnsQueryKey(scope) })
    })
    const turnsCalls = invalidate.mock.calls.filter(
      ([filters]) =>
        Array.isArray(filters?.queryKey) &&
        filters.queryKey.join(':') === agentTurnsQueryKey(scope).join(':'),
    )
    expect(turnsCalls).toHaveLength(1)

    const tracePredicateCalls = invalidate.mock.calls.filter(([filters]) => {
      if (!filters?.predicate) return false
      const matchingQuery = queryClient.getQueryCache().find({ queryKey: turnTraceKey })
      return matchingQuery !== undefined && filters.predicate(matchingQuery)
    })
    expect(tracePredicateCalls).toHaveLength(1)

    unsubscribe()
    session.disconnect()
  })
})
