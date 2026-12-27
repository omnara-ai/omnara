import type { ListAgentSubagentsResponse } from '@omnara/sdk'
import {
  getAgentQueryKey,
  listAgentSubagentsInfiniteOptions,
  listAgentSubagentsInfiniteQueryKey,
} from '@omnara/sdk/tanstack'
import { InfiniteQueryObserver, QueryClient } from '@tanstack/react-query'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import {
  client,
  connection,
  event,
  resetChatTestHarness,
  scope,
  startSession,
  toolCallBlock,
  toolResultEvent,
} from './agent-chat-test-support'
import { cursorPaginated } from './pagination'

function subagentNode(idChar: string, name: string, state: 'idle' | 'running' = 'idle') {
  return {
    id: `agt_${idChar.repeat(26)}`,
    project_id: scope.projectID,
    parent_agent_id: scope.agentID,
    name,
    state: 'active' as const,
    has_subagents: false,
    activity: {
      state,
      last_activity_at: '2026-07-14T00:00:00Z',
      open_interactions: { question_count: 0, permission_request_count: 0 },
      running_processes: { count: 0, process_ids: [] },
      working_subagents: { count: 0, agent_ids: [] },
    },
    created_at: '2026-07-14T00:00:00Z',
    updated_at: '2026-07-14T00:00:00Z',
  }
}

describe('AgentChatSession subagent query invalidation', () => {
  beforeEach(() => {
    resetChatTestHarness()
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
    const spawned = subagentNode('s', 'Spawned', 'running')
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

  it('preserves an in-flight Show more page when spawn_agent invalidates subagents and refreshes both pages', async () => {
    const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const sessionClient = client()
    const baseOptions = cursorPaginated(
      listAgentSubagentsInfiniteOptions({
        path: { orgID: scope.orgID, projectID: scope.projectID, agentID: scope.agentID },
        query: { limit: 20 },
        client: sessionClient,
      }),
    )
    const first = subagentNode('a', 'First')
    const second = subagentNode('b', 'Second')
    const spawned = subagentNode('s', 'Spawned')
    let spawnedReady = false
    let releasePageTwo: (() => void) | undefined
    let pageTwoAborted = false
    const observer = new InfiniteQueryObserver(queryClient, {
      ...baseOptions,
      staleTime: 0,
      queryFn: ({ pageParam, signal }): Promise<ListAgentSubagentsResponse> => {
        if (pageParam === 'page-2') {
          if (releasePageTwo === undefined) {
            return new Promise<ListAgentSubagentsResponse>((resolve, reject) => {
              signal.addEventListener('abort', () => {
                pageTwoAborted = true
                reject(new Error('aborted'))
              })
              releasePageTwo = () => {
                resolve({ data: [second], next_cursor: null })
              }
            })
          }
          return Promise.resolve({ data: [second], next_cursor: null })
        }
        return Promise.resolve({
          data: spawnedReady ? [spawned, first] : [first],
          next_cursor: 'page-2',
        })
      },
    })
    const unsubscribe = observer.subscribe(() => undefined)
    try {
      await vi.waitFor(() => {
        expect(observer.getCurrentResult().data?.pages).toHaveLength(1)
      })
      void observer.fetchNextPage({ cancelRefetch: false })
      await vi.waitFor(() => {
        expect(releasePageTwo).toBeDefined()
      })

      const session = startSession([], sessionClient, queryClient)
      const stream = await connection(0)
      spawnedReady = true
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
      await new Promise((resolve) => setTimeout(resolve, 0))
      releasePageTwo?.()

      await vi.waitFor(() => {
        const pages = observer.getCurrentResult().data?.pages
        expect(pages).toHaveLength(2)
        expect(pages?.[0]?.data).toEqual([spawned, first])
        expect(pages?.[1]?.data).toEqual([second])
      })
      expect(pageTwoAborted).toBe(false)
      session.disconnect()
    } finally {
      unsubscribe()
    }
  })

  it('invalidates cached agent details in the project when stop_agent completes', async () => {
    const queryClient = new QueryClient()
    const sessionClient = client()
    const stoppedPath = { ...scope, agentID: 'agt_stopped' }
    const keys = {
      stopped: getAgentQueryKey({ path: stoppedPath, client: sessionClient }),
      stoppedWithAncestors: getAgentQueryKey({
        path: stoppedPath,
        query: { include_ancestors: true },
        client: sessionClient,
      }),
      own: getAgentQueryKey({ path: scope, client: sessionClient }),
      otherProject: getAgentQueryKey({
        path: { ...stoppedPath, projectID: 'other-project' },
        client: sessionClient,
      }),
    }
    for (const key of Object.values(keys)) queryClient.setQueryData(key, {})
    const session = startSession([], sessionClient, queryClient)
    const stream = await connection(0)
    stream.push({
      event: 'model_output',
      data: event({
        sequence: 12,
        content_blocks: [{ ...toolCallBlock('stop'), name: 'stop_agent' }],
      }),
    })
    stream.push({
      event: 'tool_result',
      data: toolResultEvent({ sequence: 13, tool_call_id: 'stop', content_blocks: [] }),
    })

    await vi.waitFor(() => {
      expect(queryClient.getQueryState(keys.stopped)?.isInvalidated).toBe(true)
      expect(queryClient.getQueryState(keys.stoppedWithAncestors)?.isInvalidated).toBe(true)
    })
    expect(queryClient.getQueryState(keys.own)?.isInvalidated).toBe(false)
    expect(queryClient.getQueryState(keys.otherProject)?.isInvalidated).toBe(false)
    session.disconnect()
  })

  it('refreshes the parent subagent list and its leaf listing when a descendant tool call update opens an interaction', async () => {
    const queryClient = new QueryClient()
    const sessionClient = client()
    const subagentsKey = (agentID: string) =>
      listAgentSubagentsInfiniteQueryKey({
        path: { ...scope, agentID },
        query: { limit: 20 },
        client: sessionClient,
      })
    const keys = {
      parent: subagentsKey('agt_parent'),
      quietParent: subagentsKey('agt_quiet'),
      unrelated: subagentsKey('agt_unrelated'),
      own: subagentsKey(scope.agentID),
    }
    const leadAsLeaf = { ...subagentNode('p', 'Lead'), id: 'agt_parent', has_subagents: false }
    const otherNode = { ...subagentNode('o', 'Other'), id: 'agt_other', has_subagents: false }
    queryClient.setQueryData(keys.parent, { pages: [], pageParams: [] })
    queryClient.setQueryData(keys.quietParent, { pages: [], pageParams: [] })
    queryClient.setQueryData(keys.unrelated, {
      pages: [{ data: [otherNode], next_cursor: null }],
      pageParams: [{}],
    })
    queryClient.setQueryData(keys.own, {
      pages: [{ data: [leadAsLeaf], next_cursor: null }],
      pageParams: [{}],
    })
    const session = startSession([], sessionClient, queryClient)
    const stream = await connection(0)
    const descendantUpdate = {
      org_id: 'org',
      project_id: 'project',
      agent_profile_id: null,
      root_agent_id: 'agent',
      state: 'awaiting_permission' as const,
    }
    stream.push({
      event: 'tool_call_update',
      data: {
        ...descendantUpdate,
        agent_id: 'agt_quiet_child',
        parent_agent_id: 'agt_quiet',
        tool_call_id: 'quiet-call',
      },
    })
    stream.push({
      event: 'tool_call_update',
      data: {
        ...descendantUpdate,
        agent_id: 'agt_child',
        parent_agent_id: 'agt_parent',
        tool_call_id: 'permission-call',
        interaction_update: {
          id: 'int_permission',
          interaction_kind: 'permission',
          state: 'open',
        },
      },
    })

    await vi.waitFor(() => {
      expect(queryClient.getQueryState(keys.parent)?.isInvalidated).toBe(true)
      expect(queryClient.getQueryState(keys.own)?.isInvalidated).toBe(true)
    })
    expect(queryClient.getQueryState(keys.quietParent)?.isInvalidated).toBe(false)
    expect(queryClient.getQueryState(keys.unrelated)?.isInvalidated).toBe(false)
    session.disconnect()
  })
})
