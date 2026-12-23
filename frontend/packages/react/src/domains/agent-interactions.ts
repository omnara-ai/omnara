import {
  type Actor,
  type AgentEvent,
  type ListAgentInteractionsResponse,
  type OmnaraClient,
  sdk,
} from '@omnara/sdk'
import {
  getActorOptions,
  getAgentQueryKey,
  listAgentInteractionsOptions,
  listAgentInteractionsQueryKey,
} from '@omnara/sdk/tanstack'
import { type QueryClient, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'

import { useOmnaraClient } from '../omnara-client'
import type { AgentChatScope } from './agent-chat-types'
import { agentInputBacklogQueryKey } from './agent-input-backlog'
import { invalidateAgentLists } from './agents'
import { generatedQueryKey } from './query-keys'

const openInteractionsQuery = { state: 'open', limit: 100, include_subagents: true } as const

/** The query key for an agent's open interactions, shared by everything that
 * reads or invalidates them (the hook, the resolve mutation, and the chat
 * session). */
export function openAgentInteractionsQueryKey(client: OmnaraClient, path: AgentChatScope) {
  return listAgentInteractionsQueryKey({ path, query: openInteractionsQuery, client })
}

/**
 * Open interactions for an agent and its subagents. The chat session refreshes
 * this query from stream frames: tool-call events and tool_call_update frames,
 * which the stream sends for the agent and every subagent beneath it.
 */
export function useAgentInteractions(
  orgID: string,
  projectID: string,
  agentID: string,
  options?: { refetchInterval?: number | false },
) {
  const client = useOmnaraClient()
  return useQuery({
    ...listAgentInteractionsOptions({
      path: { orgID, projectID, agentID },
      query: openInteractionsQuery,
      client,
    }),
    refetchInterval: options?.refetchInterval,
  })
}

export function useResolveAgentInteraction(orgID: string, projectID: string, agentID: string) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  const queryKey = openAgentInteractionsQueryKey(client, { orgID, projectID, agentID })
  return useMutation({
    mutationFn: async ({
      interactionID,
      body,
      targetAgentID = agentID,
    }: {
      interactionID: string
      body: Parameters<typeof sdk.resolveAgentInteraction>[0]['body']
      targetAgentID?: string
    }) => {
      const { data } = await sdk.resolveAgentInteraction({
        client,
        path: { orgID, projectID, agentID: targetAgentID, interactionID },
        body,
      })
      return data
    },
    onMutate: async ({ interactionID }) => {
      await queryClient.cancelQueries({ queryKey })
      const previous = queryClient.getQueryData<ListAgentInteractionsResponse>(queryKey)
      queryClient.setQueryData<ListAgentInteractionsResponse>(queryKey, (current) =>
        current == null
          ? current
          : { ...current, data: current.data.filter((item) => item.id !== interactionID) },
      )
      return { previous }
    },
    onError: (_error, _variables, context) => {
      if (context?.previous != null) queryClient.setQueryData(queryKey, context.previous)
    },
    onSettled: async () => {
      await queryClient.invalidateQueries({ queryKey })
    },
  })
}

export function useCancelAgent(orgID: string, projectID: string, agentID: string) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  const scope = { orgID, projectID, agentID }
  return useMutation({
    mutationFn: async () => (await sdk.cancelAgent({ client, path: scope })).data,
    onSuccess: async () => {
      await Promise.all([
        queryClient.invalidateQueries({
          queryKey: getAgentQueryKey({ path: scope, client }),
        }),
        invalidateAgentLists(queryClient, client, orgID, projectID),
        queryClient.invalidateQueries({
          queryKey: openAgentInteractionsQueryKey(client, scope),
        }),
        queryClient.invalidateQueries({
          queryKey: agentInputBacklogQueryKey(client, scope),
        }),
      ])
    },
  })
}

const subagentTools: ReadonlySet<string> = new Set([
  'spawn_agent',
  'send_agent_message',
  'stop_agent',
])
const stopAgentTools: ReadonlySet<string> = new Set(['stop_agent'])

function resultOfBuiltInTool(
  event: AgentEvent,
  hasEvent: (matches: (event: AgentEvent) => boolean) => boolean,
  tools: ReadonlySet<string>,
): boolean {
  if (event.event_kind !== 'tool_result') return false
  return hasEvent(
    (candidate) =>
      candidate.event_kind === 'model_output' &&
      candidate.content_blocks.some(
        (block) =>
          block.type === 'tool_call' &&
          block.tool_call_id === event.tool_call_id &&
          block.tool_type === 'built_in' &&
          tools.has(block.name),
      ),
  )
}

function isAgentActor(actor: Actor): boolean {
  return actor.provider === 'omnara' && actor.provider_user_id.startsWith('agt_')
}

async function sentBySubagent(
  queryClient: QueryClient,
  client: OmnaraClient,
  scope: AgentChatScope,
  event: AgentEvent,
): Promise<boolean> {
  if (event.event_kind !== 'agent_input' || event.actor_id == null) return false
  const actor = await queryClient
    .query({
      ...getActorOptions({
        path: { orgID: scope.orgID, projectID: scope.projectID, actorID: event.actor_id },
        client,
      }),
      staleTime: 'static',
    })
    .catch(() => null)
  return actor != null && isAgentActor(actor)
}

export async function invalidateSubagentList(
  queryClient: QueryClient,
  client: OmnaraClient,
  scope: AgentChatScope,
  event: AgentEvent,
  hasEvent: (matches: (event: AgentEvent) => boolean) => boolean,
): Promise<void> {
  if (resultOfBuiltInTool(event, hasEvent, stopAgentTools)) {
    void invalidateOtherAgentDetails(queryClient, scope)
  }
  if (
    !resultOfBuiltInTool(event, hasEvent, subagentTools) &&
    !(await sentBySubagent(queryClient, client, scope, event))
  ) {
    return
  }
  await invalidateAgentLists(queryClient, client, scope.orgID, scope.projectID)
}

function invalidateOtherAgentDetails(queryClient: QueryClient, scope: AgentChatScope) {
  return queryClient.invalidateQueries(
    {
      predicate: (query) => {
        const entry = generatedQueryKey(query)
        return (
          entry?._id === 'getAgent' &&
          entry.path?.orgID === scope.orgID &&
          entry.path.projectID === scope.projectID &&
          entry.path.agentID !== scope.agentID
        )
      },
    },
    { cancelRefetch: false },
  )
}
