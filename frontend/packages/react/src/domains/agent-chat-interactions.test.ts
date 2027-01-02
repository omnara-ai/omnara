import { QueryClient } from '@tanstack/react-query'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import {
  client,
  connection,
  resetChatTestHarness,
  scope,
  startSession,
  userInputEvent,
  waitForSnapshot,
} from './agent-chat-test-support'
import { openAgentInteractionsQueryKey } from './agent-interactions'

describe('AgentChatSession interactions', () => {
  beforeEach(resetChatTestHarness)

  it('refreshes interaction transitions and cached open calls across the agent tree', async () => {
    const routing = {
      org_id: scope.orgID,
      project_id: scope.projectID,
      agent_id: scope.agentID,
      agent_profile_id: null,
      parent_agent_id: null,
      root_agent_id: scope.agentID,
    }
    const queryClient = new QueryClient()
    const sessionClient = client()
    const key = openAgentInteractionsQueryKey(sessionClient, scope)
    queryClient.setQueryData(key, { data: [{ tool_call_id: 'tcl_open' }] })
    const invalidate = vi.spyOn(queryClient, 'invalidateQueries')
    const session = startSession([], sessionClient, queryClient)
    const stream = await connection(0)
    for (const state of ['ready', 'running', 'waiting', 'completed'] as const) {
      stream.push({
        event: 'tool_call_update',
        data: { ...routing, tool_call_id: 'tcl_unrelated', state },
      })
    }
    stream.push({ event: 'agent_input', data: userInputEvent() })
    await waitForSnapshot(session, (state) => state.messages.at(-1)?.id === 'input-event')
    expect(invalidate).not.toHaveBeenCalledWith({ queryKey: key })
    invalidate.mockClear()
    stream.push({
      event: 'tool_call_update',
      data: {
        ...routing,
        tool_call_id: 'tcl_question',
        agent_id: 'agt_child',
        state: 'waiting',
        interaction_update: { id: 'ain_question', interaction_kind: 'question', state: 'open' },
      },
    })
    await vi.waitFor(() => {
      expect(invalidate).toHaveBeenCalledTimes(1)
    })
    stream.push({
      event: 'tool_call_update',
      data: { ...routing, tool_call_id: 'tcl_open', state: 'completed' },
    })
    await vi.waitFor(() => {
      expect(invalidate).toHaveBeenCalledTimes(2)
    })
    stream.push({
      event: 'tool_call_update',
      data: {
        ...routing,
        tool_call_id: 'tcl_question',
        agent_id: 'agt_child',
        state: 'completed',
        interaction_update: { id: 'ain_question', interaction_kind: 'question', state: 'resolved' },
      },
    })
    await vi.waitFor(() => {
      expect(invalidate).toHaveBeenCalledTimes(3)
    })
    stream.push({
      event: 'tool_call_update',
      data: { ...routing, tool_call_id: 'tcl_permission', state: 'awaiting_permission' },
    })
    await vi.waitFor(() => {
      expect(invalidate).toHaveBeenCalledTimes(4)
    })
    session.disconnect()
  })
})
