import {
  type Agent,
  ApiError,
  type GetAgentResponse,
  type GetAgentSubagentsResponse,
  type ListAgentsData,
  type ListOrgAgentsData,
  type OmnaraClient,
  sdk,
} from '@omnara/sdk'
import {
  getAgentConfigOptions,
  getAgentOptions,
  getAgentQueryKey,
  getAgentSubagentsInfiniteOptions,
  getAgentSubagentsOptions,
  getOrgOverviewQueryKey,
  listAgentProfilesQueryKey,
  listAgentsInfiniteOptions,
  listAgentsQueryKey,
  listOrgAgentProfilesQueryKey,
  listOrgAgentsInfiniteOptions,
  listOrgAgentsQueryKey,
} from '@omnara/sdk/tanstack'
import {
  keepPreviousData,
  type QueryClient,
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
  useSuspenseQuery,
} from '@tanstack/react-query'
import { useState } from 'react'

import { useOmnaraClient } from '../omnara-client'
import {
  activeAgentPollIntervalMs,
  activeAgentsRefetchInterval,
  isAgentActive,
} from './agent-activity'
import {
  type ListFilters,
  type ListSort,
  type PaginatedListOptions,
  paginatedListOptions,
} from './list-options'
import { cursorPaginated } from './pagination'
import { generatedQueryKey } from './query-keys'
import { useScopedMutation } from './scoped-mutation'

export type AgentListFilters = ListFilters<ListAgentsData>
export type AgentListSort = ListSort<ListAgentsData>
export type AgentListOptions = PaginatedListOptions<ListAgentsData> & {
  /** Defaults to true. */
  poll?: boolean
}

function agentListRefetchInterval(activityState: AgentListFilters['activity_state']) {
  const filtersOnLiveStatus = activityState !== undefined && activityState !== 'archived'
  return activeAgentsRefetchInterval(
    (data: { pages: { data: Agent[] }[] } | undefined) =>
      data?.pages.flatMap((page) => page.data) ?? [],
    filtersOnLiveStatus ? () => activeAgentPollIntervalMs : undefined,
  )
}

function agentRefetchInterval(
  refetchInterval?: (data: GetAgentResponse | undefined) => number | false,
) {
  return activeAgentsRefetchInterval(
    (data: GetAgentResponse | undefined) => (data ? [data.agent] : []),
    refetchInterval,
  )
}

export function useAgents(orgID: string, projectID: string, options?: AgentListOptions) {
  const client = useOmnaraClient()
  const list = paginatedListOptions<ListAgentsData>(options)
  return useInfiniteQuery({
    ...cursorPaginated(
      listAgentsInfiniteOptions({
        path: { orgID, projectID },
        query: list.query,
        client,
      }),
    ),
    enabled: list.enabled,
    placeholderData: keepPreviousData,
    refetchInterval:
      options?.poll === false ? false : agentListRefetchInterval(options?.filters?.activity_state),
  })
}

export type OrgAgentListOptions = PaginatedListOptions<ListOrgAgentsData>

export function useOrgAgents(orgID: string, options?: OrgAgentListOptions) {
  const client = useOmnaraClient()
  const list = paginatedListOptions<ListOrgAgentsData>(options)
  return useInfiniteQuery({
    ...cursorPaginated(
      listOrgAgentsInfiniteOptions({
        path: { orgID },
        query: list.query,
        client,
      }),
    ),
    enabled: list.enabled,
    placeholderData: keepPreviousData,
    refetchInterval: agentListRefetchInterval(options?.filters?.activity_state),
  })
}

export function useAgent(
  orgID: string,
  projectID: string,
  agentID: string,
  options?: { refetchInterval?: (data: GetAgentResponse | undefined) => number | false },
) {
  const client = useOmnaraClient()
  return useSuspenseQuery({
    ...getAgentOptions({ path: { orgID, projectID, agentID }, client }),
    refetchInterval: agentRefetchInterval(options?.refetchInterval),
  })
}

export function useAgentQuery(orgID: string, projectID: string, agentID?: string) {
  const client = useOmnaraClient()
  return useQuery({
    ...getAgentOptions({ path: { orgID, projectID, agentID: agentID ?? '' }, client }),
    enabled: agentID !== undefined,
    refetchInterval: agentRefetchInterval(),
  })
}

export const SUBAGENT_PAGE_SIZE = 20

export function useAgentSubagents(
  orgID: string,
  projectID: string,
  agentID: string,
  options: { agentActive: boolean },
) {
  const client = useOmnaraClient()
  return useQuery({
    ...getAgentSubagentsOptions({
      path: { orgID, projectID, agentID },
      query: { limit: SUBAGENT_PAGE_SIZE },
      client,
    }),
    staleTime: 0,
    placeholderData: (previousData) =>
      previousData?.agents.some((node) => node.id === agentID) ? previousData : undefined,
    refetchInterval: activeAgentsRefetchInterval(
      (data: GetAgentSubagentsResponse | undefined) => data?.agents ?? [],
      () => (options.agentActive ? activeAgentPollIntervalMs : false),
    ),
  })
}

export function useAgentSubagentBranch(
  orgID: string,
  projectID: string,
  parentAgentID: string,
  options: { enabled: boolean; limit: number; parentActive: boolean },
) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  const generated = getAgentSubagentsInfiniteOptions({
    path: { orgID, projectID, agentID: parentAgentID },
    query: { parent_agent_id: parentAgentID, limit: options.limit },
    client,
  })
  const [activity, setActivity] = useState(() => ({
    wasActive: options.parentActive,
    settledDataUpdatedAt: -1,
  }))
  let settledDataUpdatedAt = activity.settledDataUpdatedAt
  if (activity.wasActive !== options.parentActive) {
    const state = queryClient.getQueryState(generated.queryKey)
    settledDataUpdatedAt =
      activity.wasActive && !options.parentActive
        ? Math.max(state?.dataUpdatedAt ?? 0, state?.errorUpdatedAt ?? 0)
        : -1
    setActivity({ wasActive: options.parentActive, settledDataUpdatedAt })
  }
  return useInfiniteQuery({
    ...generated,
    initialPageParam: { path: generated.queryKey[0].path },
    getNextPageParam: (lastPage: GetAgentSubagentsResponse) =>
      lastPage.branches.find((branch) => branch.parent_agent_id === parentAgentID)?.next_cursor ??
      undefined,
    enabled: options.enabled,
    staleTime: 0,
    refetchInterval: (query) => {
      if (options.parentActive) return activeAgentPollIntervalMs
      if (
        settledDataUpdatedAt >= 0 &&
        Math.max(query.state.dataUpdatedAt, query.state.errorUpdatedAt) <= settledDataUpdatedAt
      ) {
        return 1
      }
      const agents = query.state.data?.pages.flatMap((page) => page.agents) ?? []
      return agents.some(isAgentActive) ? activeAgentPollIntervalMs : false
    },
  })
}

export function useCreateAgentConfig(orgID: string, projectID: string) {
  return useScopedMutation(sdk.createAgentConfig, { orgID, projectID })
}

export function useAgentConfig(orgID: string, projectID: string, agentConfigID?: string) {
  const client = useOmnaraClient()
  return useQuery({
    ...getAgentConfigOptions({
      path: { orgID, projectID, agentConfigID: agentConfigID ?? '' },
      client,
    }),
    enabled: agentConfigID !== undefined,
  })
}

export function useUpdateAgentConfig(orgID: string, projectID: string, agentID: string) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  const invalidateAgent = async () => {
    await queryClient.invalidateQueries({
      queryKey: getAgentQueryKey({ path: { orgID, projectID, agentID }, client }),
    })
  }
  return useScopedMutation(
    sdk.updateAgentConfig,
    { orgID, projectID, agentID },
    {
      onSuccess: invalidateAgent,
      onError: async (error) => {
        if (error instanceof ApiError && error.status === 409) {
          await invalidateAgent()
        }
      },
    },
  )
}

export function invalidateAgentLists(
  queryClient: QueryClient,
  client: OmnaraClient,
  orgID: string,
  projectID: string,
) {
  return Promise.all([
    queryClient.invalidateQueries({
      queryKey: listAgentsQueryKey({ path: { orgID, projectID }, client }),
    }),
    queryClient.invalidateQueries({
      queryKey: listOrgAgentsQueryKey({ path: { orgID }, client }),
    }),
    queryClient.invalidateQueries({
      predicate: (query) => {
        const entry = generatedQueryKey(query)
        return (
          entry?._id === 'getAgentSubagents' &&
          entry.path?.orgID === orgID &&
          entry.path.projectID === projectID
        )
      },
    }),
  ])
}

export function invalidateAgentListsAndCounts(
  queryClient: QueryClient,
  client: OmnaraClient,
  orgID: string,
  projectID: string,
) {
  return Promise.all([
    invalidateAgentLists(queryClient, client, orgID, projectID),
    queryClient.invalidateQueries({
      queryKey: getOrgOverviewQueryKey({ path: { orgID }, client }),
    }),
    // Profile lists carry each profile's agent count.
    queryClient.invalidateQueries({
      queryKey: listAgentProfilesQueryKey({ path: { orgID, projectID }, client }),
    }),
    queryClient.invalidateQueries({
      queryKey: listOrgAgentProfilesQueryKey({ path: { orgID }, client }),
    }),
  ])
}

export function useCreateAgent(orgID: string, projectID: string) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  return useScopedMutation(
    sdk.createAgent,
    { orgID, projectID },
    {
      onSuccess: async () => {
        await invalidateAgentListsAndCounts(queryClient, client, orgID, projectID)
      },
    },
  )
}

export function useArchiveAgent(orgID: string, projectID: string) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (agentID: string) => {
      const { data } = await sdk.archiveAgent({ path: { orgID, projectID, agentID }, client })
      return data
    },
    onSuccess: async (data, agentID) => {
      const agentQueryKey = getAgentQueryKey({ path: { orgID, projectID, agentID }, client })
      queryClient.setQueryData<GetAgentResponse>(agentQueryKey, (current) =>
        current === undefined ? current : { ...current, agent: data.agent },
      )
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: agentQueryKey }),
        invalidateAgentListsAndCounts(queryClient, client, orgID, projectID),
      ])
    },
  })
}
