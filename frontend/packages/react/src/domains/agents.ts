import {
  type Agent,
  ApiError,
  type GetAgentResponse,
  type ListAgentsData,
  type ListAgentSubagentsResponse,
  type ListOrgAgentsData,
  type OmnaraClient,
  sdk,
} from '@omnara/sdk'
import {
  getAgentConfigOptions,
  getAgentOptions,
  getAgentQueryKey,
  getOrgOverviewQueryKey,
  listAgentConfigVersionsInfiniteOptions,
  listAgentConfigVersionsQueryKey,
  listAgentProfilesQueryKey,
  listAgentsInfiniteOptions,
  listAgentsQueryKey,
  listAgentSubagentsInfiniteOptions,
  listOrgAgentProfilesQueryKey,
  listOrgAgentsInfiniteOptions,
  listOrgAgentsQueryKey,
} from '@omnara/sdk/tanstack'
import {
  keepPreviousData,
  type Query,
  type QueryClient,
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
  useSuspenseQuery,
} from '@tanstack/react-query'
import { useEffect, useMemo, useRef, useState } from 'react'
import { z } from 'zod'

import { useOmnaraClient } from '../omnara-client'
import { activeAgentPollIntervalMs, activeAgentsRefetchInterval } from './agent-activity'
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
    (data: GetAgentResponse | undefined) => (data ? [data.agent, ...(data.ancestors ?? [])] : []),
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
  options?: {
    includeAncestors?: boolean
    refetchInterval?: (data: GetAgentResponse | undefined) => number | false
  },
) {
  const client = useOmnaraClient()
  return useSuspenseQuery({
    ...getAgentOptions({
      path: { orgID, projectID, agentID },
      query: options?.includeAncestors ? { include_ancestors: true } : undefined,
      client,
    }),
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

interface SubagentRefreshInputs {
  enabled: boolean
  parentActive: boolean
  hasKnownSubagents: boolean
  selectedAgentID: string | undefined
}

interface SubagentRefreshState {
  inputs: SubagentRefreshInputs
  pendingSettle: boolean
  pendingDiscovery: boolean
  pendingSelection: boolean
  refreshId: number
}

function sameSubagentRefreshInputs(left: SubagentRefreshInputs, right: SubagentRefreshInputs) {
  return (
    left.enabled === right.enabled &&
    left.parentActive === right.parentActive &&
    left.hasKnownSubagents === right.hasKnownSubagents &&
    left.selectedAgentID === right.selectedAgentID
  )
}

function nextSubagentRefreshOnInput(
  state: SubagentRefreshState,
  inputs: SubagentRefreshInputs,
): SubagentRefreshState | undefined {
  const previous = state.inputs
  if (sameSubagentRefreshInputs(previous, inputs)) return undefined
  if (!inputs.enabled) {
    return {
      inputs,
      pendingSettle: false,
      pendingDiscovery: false,
      pendingSelection: false,
      refreshId: state.refreshId,
    }
  }
  const pendingSettle =
    previous.parentActive !== inputs.parentActive
      ? previous.parentActive && !inputs.parentActive
      : state.pendingSettle
  const pendingDiscovery =
    inputs.hasKnownSubagents && (!previous.hasKnownSubagents || state.pendingDiscovery)
  const pendingSelection =
    previous.selectedAgentID !== inputs.selectedAgentID
      ? previous.enabled && inputs.selectedAgentID !== undefined
      : state.pendingSelection
  return { inputs, pendingSettle, pendingDiscovery, pendingSelection, refreshId: state.refreshId }
}

function consumeSubagentRefresh(
  state: SubagentRefreshState,
  isIdle: boolean,
  loadedCount: number,
): SubagentRefreshState | undefined {
  const pending = state.pendingSettle || state.pendingDiscovery || state.pendingSelection
  if (!state.inputs.enabled || !isIdle || !pending) return undefined
  const shouldRefetch = state.pendingSettle || state.pendingSelection || loadedCount === 0
  return {
    ...state,
    pendingSettle: false,
    pendingDiscovery: false,
    pendingSelection: false,
    refreshId: shouldRefetch ? state.refreshId + 1 : state.refreshId,
  }
}

const cachedSubagentPagesSchema = z.object({
  pages: z.array(
    z.object({
      data: z.array(z.object({ id: z.string(), has_subagents: z.boolean() })),
    }),
  ),
})

const cachedAgentDetailSchema = z.object({
  agent: z.object({ state: z.string() }),
})

function queryListsAgentAsLeaf(query: Query, agentID: string): boolean {
  const parsed = cachedSubagentPagesSchema.safeParse(query.state.data)
  if (!parsed.success) return false
  return parsed.data.pages.some((page) =>
    page.data.some((node) => node.id === agentID && !node.has_subagents),
  )
}

function useRevalidateArchivedSelectedAgent(
  queryClient: QueryClient,
  orgID: string,
  projectID: string,
  selectedAgentID: string | undefined,
  pages: readonly ListAgentSubagentsResponse[] | undefined,
) {
  const archivedSelectedID =
    selectedAgentID !== undefined &&
    pages?.some((page) =>
      page.data.some((node) => node.id === selectedAgentID && node.state === 'archived'),
    )
      ? selectedAgentID
      : undefined

  useEffect(() => {
    if (archivedSelectedID === undefined) return
    const predicate = (query: Query) => {
      const entry = generatedQueryKey(query)
      if (
        entry?._id !== 'getAgent' ||
        entry.path?.orgID !== orgID ||
        entry.path.projectID !== projectID ||
        entry.path.agentID !== archivedSelectedID
      ) {
        return false
      }
      const parsed = cachedAgentDetailSchema.safeParse(query.state.data)
      return parsed.success && parsed.data.agent.state !== 'archived'
    }
    if (queryClient.getQueryCache().findAll({ predicate }).length > 0) {
      void queryClient.invalidateQueries({ predicate })
    }
  }, [archivedSelectedID, orgID, projectID, queryClient])
}

export function useAgentSubagents(
  orgID: string,
  projectID: string,
  parentAgentID: string,
  options: {
    enabled: boolean
    parentActive: boolean
    hasKnownSubagents?: boolean
    selectedAgentID?: string
  },
) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  const generated = useMemo(
    () =>
      listAgentSubagentsInfiniteOptions({
        path: { orgID, projectID, agentID: parentAgentID },
        query: { limit: SUBAGENT_PAGE_SIZE },
        client,
      }),
    [orgID, projectID, parentAgentID, client],
  )
  const hasKnownSubagents = options.hasKnownSubagents ?? false
  const inputs: SubagentRefreshInputs = {
    enabled: options.enabled,
    parentActive: options.parentActive,
    hasKnownSubagents,
    selectedAgentID: options.selectedAgentID,
  }
  const [refresh, setRefresh] = useState<SubagentRefreshState>(() => ({
    inputs,
    pendingSettle: false,
    pendingDiscovery: false,
    pendingSelection: false,
    refreshId: 0,
  }))
  const inputNext = nextSubagentRefreshOnInput(refresh, inputs)
  let current = refresh
  if (inputNext) {
    current = inputNext
    setRefresh(inputNext)
  }
  const query = useInfiniteQuery({
    ...cursorPaginated(generated),
    enabled: options.enabled,
    staleTime: 0,
    refetchInterval: activeAgentsRefetchInterval(
      (data: { pages: ListAgentSubagentsResponse[] } | undefined) =>
        data?.pages.flatMap((page) => page.data) ?? [],
      (data) => {
        const hasChildren = hasKnownSubagents || (data?.pages[0]?.data.length ?? 0) > 0
        return options.parentActive && hasChildren ? activeAgentPollIntervalMs : false
      },
    ),
  })
  const consumed = consumeSubagentRefresh(
    current,
    query.fetchStatus === 'idle',
    query.data?.pages[0]?.data.length ?? 0,
  )
  if (consumed) {
    current = consumed
    setRefresh(consumed)
  }
  const { refreshId } = current
  const lastRefreshedId = useRef(0)
  useEffect(() => {
    if (refreshId === 0 || lastRefreshedId.current === refreshId) return
    lastRefreshedId.current = refreshId
    void queryClient.refetchQueries(
      { queryKey: generated.queryKey, exact: true },
      { cancelRefetch: false },
    )
  }, [refreshId, queryClient, generated.queryKey])
  useRevalidateArchivedSelectedAgent(
    queryClient,
    orgID,
    projectID,
    options.selectedAgentID,
    query.data?.pages,
  )
  return query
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

/** Configs an agent has run with, newest first. Version 1 is its launch config. */
export function useAgentConfigVersions(
  orgID: string,
  projectID: string,
  agentID: string,
  options?: { enabled?: boolean; limit?: number },
) {
  const client = useOmnaraClient()
  return useInfiniteQuery({
    ...cursorPaginated(
      listAgentConfigVersionsInfiniteOptions({
        path: { orgID, projectID, agentID },
        query: { limit: options?.limit ?? 50 },
        client,
      }),
    ),
    enabled: options?.enabled ?? true,
  })
}

export function useUpdateAgentConfig(orgID: string, projectID: string, agentID: string) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  const invalidateAgent = async () => {
    await Promise.all([
      queryClient.invalidateQueries({
        queryKey: getAgentQueryKey({ path: { orgID, projectID, agentID }, client }),
      }),
      queryClient.invalidateQueries({
        queryKey: listAgentConfigVersionsQueryKey({ path: { orgID, projectID, agentID }, client }),
      }),
    ])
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

const queuedSubagentRefetches = new WeakSet<Query>()

export async function invalidateSubagentQueries(
  queryClient: QueryClient,
  orgID: string,
  projectID: string,
  parentAgentID?: string,
) {
  const predicate = (query: Query) => {
    const entry = generatedQueryKey(query)
    if (
      entry?._id !== 'listAgentSubagents' ||
      entry.path?.orgID !== orgID ||
      entry.path.projectID !== projectID
    ) {
      return false
    }
    if (parentAgentID === undefined) return true
    return entry.path.agentID === parentAgentID || queryListsAgentAsLeaf(query, parentAgentID)
  }
  const inFlight = queryClient
    .getQueryCache()
    .findAll({ predicate, type: 'active' })
    .filter(
      (query) => query.state.fetchStatus === 'fetching' && !queuedSubagentRefetches.has(query),
    )
  for (const query of inFlight) queuedSubagentRefetches.add(query)
  try {
    await queryClient.invalidateQueries({ predicate }, { cancelRefetch: false })
  } finally {
    for (const query of inFlight) queuedSubagentRefetches.delete(query)
  }
  const followUps = inFlight.filter((query) => query.isActive())
  if (followUps.length > 0) {
    await Promise.all(
      followUps.map((query) =>
        queryClient.refetchQueries(
          { queryKey: query.queryKey, exact: true },
          { cancelRefetch: false },
        ),
      ),
    )
  }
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
    invalidateSubagentQueries(queryClient, orgID, projectID),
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
      queryClient.setQueriesData<GetAgentResponse>({ queryKey: agentQueryKey }, (current) =>
        current === undefined ? current : { ...current, agent: data.agent },
      )
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: agentQueryKey }),
        invalidateAgentListsAndCounts(queryClient, client, orgID, projectID),
      ])
    },
  })
}
