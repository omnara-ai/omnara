import {
  type ListAgentProfilesData,
  type ListOrgAgentProfilesData,
  type OmnaraClient,
  type RestoreAgentProfileVersionRequest,
  sdk,
  type UpdateAgentProfileRequest,
} from '@omnara/sdk'
import {
  getAgentProfileOptions,
  getAgentProfileQueryKey,
  getAgentProfileVersionOptions,
  getOrgOverviewQueryKey,
  listAgentProfilesInfiniteOptions,
  listAgentProfilesQueryKey,
  listAgentProfileVersionsInfiniteOptions,
  listAgentProfileVersionsQueryKey,
  listOrgAgentProfilesInfiniteOptions,
  listOrgAgentProfilesQueryKey,
} from '@omnara/sdk/tanstack'
import {
  type QueryClient,
  useInfiniteQuery,
  useMutation,
  useQuery,
  useQueryClient,
  useSuspenseQuery,
} from '@tanstack/react-query'

import { useOmnaraClient } from '../omnara-client'
import {
  type ListFilters,
  type ListSort,
  type PaginatedListOptions,
  paginatedListOptions,
} from './list-options'
import { cursorPaginated } from './pagination'
import { removeQueryWhenInactive } from './query-keys'
import { useScopedMutation } from './scoped-mutation'

export type AgentProfileListFilters = ListFilters<ListAgentProfilesData>
export type AgentProfileListSort = ListSort<ListAgentProfilesData>
export type AgentProfileListOptions = PaginatedListOptions<ListAgentProfilesData>

export function useAgentProfiles(
  orgID: string,
  projectID: string,
  options?: AgentProfileListOptions,
) {
  const client = useOmnaraClient()
  const list = paginatedListOptions<ListAgentProfilesData>(options)
  return useInfiniteQuery({
    ...cursorPaginated(
      listAgentProfilesInfiniteOptions({
        path: { orgID, projectID },
        query: list.query,
        client,
      }),
    ),
    enabled: list.enabled,
  })
}

export type OrgAgentProfileListOptions = PaginatedListOptions<ListOrgAgentProfilesData>

export function useOrgAgentProfiles(orgID: string, options?: OrgAgentProfileListOptions) {
  const client = useOmnaraClient()
  const list = paginatedListOptions<ListOrgAgentProfilesData>(options)
  return useInfiniteQuery({
    ...cursorPaginated(
      listOrgAgentProfilesInfiniteOptions({
        path: { orgID },
        query: list.query,
        client,
      }),
    ),
    enabled: list.enabled,
  })
}

export function useAgentProfile(orgID: string, projectID: string, agentProfileID: string) {
  const client = useOmnaraClient()
  return useSuspenseQuery(
    getAgentProfileOptions({ path: { orgID, projectID, agentProfileID }, client }),
  )
}

export function useAgentProfileQuery(orgID: string, projectID: string, agentProfileID?: string) {
  const client = useOmnaraClient()
  return useQuery({
    ...getAgentProfileOptions({
      path: { orgID, projectID, agentProfileID: agentProfileID ?? '' },
      client,
    }),
    enabled: agentProfileID !== undefined,
  })
}

export function useCreateAgentProfile(orgID: string, projectID: string) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  return useScopedMutation(
    sdk.createAgentProfile,
    { orgID, projectID },
    {
      onSuccess: async () => {
        await Promise.all([
          queryClient.invalidateQueries({
            queryKey: listAgentProfilesQueryKey({ path: { orgID, projectID }, client }),
          }),
          queryClient.invalidateQueries({
            queryKey: listOrgAgentProfilesQueryKey({ path: { orgID }, client }),
          }),
          queryClient.invalidateQueries({
            queryKey: getOrgOverviewQueryKey({ path: { orgID }, client }),
          }),
        ])
      },
    },
  )
}

export function useUpdateAgentProfile(orgID: string, projectID: string) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async ({
      agentProfileID,
      ...body
    }: UpdateAgentProfileRequest & { agentProfileID: string }) => {
      const { data } = await sdk.updateAgentProfile({
        path: { orgID, projectID, agentProfileID },
        body,
        client,
      })
      return data
    },
    onSuccess: async (data, { agentProfileID }) => {
      queryClient.setQueryData(
        getAgentProfileQueryKey({ path: { orgID, projectID, agentProfileID }, client }),
        data,
      )
      await Promise.all([
        queryClient.invalidateQueries({
          queryKey: listAgentProfilesQueryKey({ path: { orgID, projectID }, client }),
        }),
        queryClient.invalidateQueries({
          queryKey: listOrgAgentProfilesQueryKey({ path: { orgID }, client }),
        }),
        queryClient.invalidateQueries({
          queryKey: getAgentProfileQueryKey({
            path: { orgID, projectID, agentProfileID },
            client,
          }),
        }),
        invalidateAgentProfileVersions(queryClient, client, orgID, projectID, agentProfileID),
      ])
    },
  })
}

export function useRenameAgentProfile(orgID: string, projectID: string) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async ({ agentProfileID, name }: { agentProfileID: string; name: string }) => {
      const { data } = await sdk.renameAgentProfile({
        path: { orgID, projectID, agentProfileID },
        body: { name },
        client,
      })
      return data
    },
    onSuccess: async (data, { agentProfileID }) => {
      queryClient.setQueryData(
        getAgentProfileQueryKey({ path: { orgID, projectID, agentProfileID }, client }),
        data,
      )
      await Promise.all([
        queryClient.invalidateQueries({
          queryKey: listAgentProfilesQueryKey({ path: { orgID, projectID }, client }),
        }),
        queryClient.invalidateQueries({
          queryKey: listOrgAgentProfilesQueryKey({ path: { orgID }, client }),
        }),
        queryClient.invalidateQueries({
          queryKey: getAgentProfileQueryKey({
            path: { orgID, projectID, agentProfileID },
            client,
          }),
        }),
        queryClient.invalidateQueries({
          queryKey: getOrgOverviewQueryKey({ path: { orgID }, client }),
        }),
      ])
    },
  })
}

export function useDeleteAgentProfile(orgID: string, projectID: string) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async (agentProfileID: string) => {
      const { data } = await sdk.deleteAgentProfile({
        path: { orgID, projectID, agentProfileID },
        client,
      })
      return data
    },
    onSuccess: async (_data, agentProfileID) => {
      removeQueryWhenInactive(
        queryClient,
        getAgentProfileQueryKey({ path: { orgID, projectID, agentProfileID }, client }),
      )
      await Promise.all([
        queryClient.invalidateQueries({
          queryKey: listAgentProfilesQueryKey({ path: { orgID, projectID }, client }),
        }),
        queryClient.invalidateQueries({
          queryKey: listOrgAgentProfilesQueryKey({ path: { orgID }, client }),
        }),
        queryClient.invalidateQueries({
          queryKey: getOrgOverviewQueryKey({ path: { orgID }, client }),
        }),
      ])
    },
  })
}

/** Version history of one agent profile, newest generation first. */
export function useAgentProfileVersions(
  orgID: string,
  projectID: string,
  agentProfileID: string,
  options?: { enabled?: boolean; limit?: number },
) {
  const client = useOmnaraClient()
  return useInfiniteQuery({
    ...cursorPaginated(
      listAgentProfileVersionsInfiniteOptions({
        path: { orgID, projectID, agentProfileID },
        query: { limit: options?.limit ?? 50 },
        client,
      }),
    ),
    enabled: options?.enabled ?? true,
  })
}

/** One agent profile version with its full config. Versions never change. */
export function useAgentProfileVersion(
  orgID: string,
  projectID: string,
  agentProfileID: string,
  generation?: number,
) {
  const client = useOmnaraClient()
  return useQuery({
    ...getAgentProfileVersionOptions({
      path: { orgID, projectID, agentProfileID, generation: generation ?? 1 },
      client,
    }),
    enabled: generation !== undefined,
    staleTime: Infinity,
  })
}

export function useRestoreAgentProfileVersion(orgID: string, projectID: string) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: async ({
      agentProfileID,
      generation,
      ...body
    }: RestoreAgentProfileVersionRequest & { agentProfileID: string; generation: number }) => {
      const { data } = await sdk.restoreAgentProfileVersion({
        path: { orgID, projectID, agentProfileID, generation },
        body,
        client,
      })
      return data
    },
    onSuccess: async (data, { agentProfileID }) => {
      queryClient.setQueryData(
        getAgentProfileQueryKey({ path: { orgID, projectID, agentProfileID }, client }),
        data,
      )
      await Promise.all([
        queryClient.invalidateQueries({
          queryKey: listAgentProfilesQueryKey({ path: { orgID, projectID }, client }),
        }),
        queryClient.invalidateQueries({
          queryKey: listOrgAgentProfilesQueryKey({ path: { orgID }, client }),
        }),
        invalidateAgentProfileVersions(queryClient, client, orgID, projectID, agentProfileID),
      ])
    },
  })
}

function invalidateAgentProfileVersions(
  queryClient: QueryClient,
  client: OmnaraClient,
  orgID: string,
  projectID: string,
  agentProfileID: string,
) {
  return queryClient.invalidateQueries({
    queryKey: listAgentProfileVersionsQueryKey({
      path: { orgID, projectID, agentProfileID },
      client,
    }),
  })
}
