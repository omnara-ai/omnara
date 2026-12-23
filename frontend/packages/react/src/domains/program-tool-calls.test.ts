import { QueryClient, QueryObserver } from '@tanstack/react-query'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import {
  client,
  connection,
  resetChatTestHarness,
  scope,
  startSession,
} from './agent-chat-test-support'
import { openAgentInteractionsQueryKey } from './agent-interactions'
import { ToolCallQueryRefresher } from './program-tool-calls'

const toolCallRouting = {
  org_id: 'org',
  project_id: 'project',
  agent_id: 'agent',
  agent_profile_id: null,
  parent_agent_id: null,
  root_agent_id: 'agent',
}

describe('program tool call stream refreshes', () => {
  beforeEach(resetChatTestHarness)
  afterEach(() => {
    vi.useRealTimers()
  })

  it('stops refreshing once canceled', () => {
    vi.useFakeTimers()
    const queryClient = new QueryClient()
    const invalidate = vi.spyOn(queryClient, 'invalidateQueries').mockResolvedValue()
    const refresher = new ToolCallQueryRefresher(queryClient, client(), {
      orgID: 'org',
      projectID: 'project',
      agentID: 'agent',
    })

    refresher.refresh()
    const refreshed = invalidate.mock.calls.length
    expect(refreshed).toBeGreaterThan(0)
    refresher.refresh()
    refresher.cancel()
    vi.advanceTimersByTime(5_000)
    expect(invalidate).toHaveBeenCalledTimes(refreshed)

    refresher.refresh()
    expect(invalidate.mock.calls.length).toBeGreaterThan(refreshed)
    refresher.cancel()
  })

  it('loads open interactions again when connecting during their first load', async () => {
    const queryClient = new QueryClient()
    const sessionClient = client()
    const loads: ((value: string) => void)[] = []
    const interactions = new QueryObserver(queryClient, {
      queryKey: openAgentInteractionsQueryKey(sessionClient, scope),
      queryFn: () => new Promise<string>((resolve) => loads.push(resolve)),
    })
    const unsubscribe = interactions.subscribe(() => undefined)
    const session = startSession([], sessionClient, queryClient)
    await connection(0)
    loads[0]?.('before connecting')
    await vi.waitFor(() => {
      expect(loads).toHaveLength(2)
    })
    session.disconnect()
    unsubscribe()
  })

  it('refreshes interactions, and a program call command tool calls, on tool call update frames', async () => {
    const queryClient = new QueryClient()
    const invalidate = vi.spyOn(queryClient, 'invalidateQueries').mockResolvedValue()
    const session = startSession([], client(), queryClient)
    const stream = await connection(0)
    invalidate.mockClear()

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
})
