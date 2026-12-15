import { ApiError, type GetCurrentOrgMembershipError, sdk } from '@omnara/sdk'
import {
  getCurrentOrgMembershipOptions,
  getCurrentOrgMembershipQueryKey,
  getCurrentUserOptions,
  getOrgOverviewQueryKey,
} from '@omnara/sdk/tanstack'
import { useQuery, useQueryClient } from '@tanstack/react-query'

import { useOmnaraClient } from '../omnara-client'
import { invalidateAgentLists } from './agents'
import { useScopedMutation } from './scoped-mutation'

function accessDenied(error: GetCurrentOrgMembershipError | null) {
  return error instanceof ApiError && [401, 403, 404].includes(error.status)
}

export function useCurrentOrgMembership(orgID: string) {
  const client = useOmnaraClient()
  return useQuery({
    ...getCurrentOrgMembershipOptions({ client, path: { orgID } }),
    refetchInterval: ({ state }) => {
      if (accessDenied(state.error)) return false
      return state.data?.assistant_setup_pending ? 5_000 : false
    },
  })
}

export function useUpdateCurrentOrgMembership(orgID: string) {
  const client = useOmnaraClient()
  const cache = useQueryClient()
  const { queryKey } = getCurrentOrgMembershipOptions({ client, path: { orgID } })
  const me = getCurrentUserOptions({ client })
  return useScopedMutation(
    sdk.updateCurrentOrgMembership,
    { orgID },
    {
      onMutate: () => cache.getQueryState(queryKey),
      onSuccess: async (membership, _, before) => {
        const current = cache.getQueryState(queryKey)
        if (
          before?.data &&
          before.data === current?.data &&
          before.dataUpdateCount === current.dataUpdateCount
        ) {
          if (membership.user_id !== before.data.user_id) {
            await Promise.all([
              cache.resetQueries({ queryKey }),
              cache.resetQueries({ queryKey: me.queryKey }),
            ])
            return
          }
          if (
            !accessDenied(current.error) &&
            before.data.assistant?.agent_id !== membership.assistant?.agent_id
          ) {
            await cache.resetQueries({ queryKey })
            return
          }
        }
        await cache.invalidateQueries({ queryKey })
      },
    },
  )
}

export function useCreateAssistantAgent(orgID: string) {
  const client = useOmnaraClient()
  const cache = useQueryClient()
  return useScopedMutation(
    sdk.createAssistantAgent,
    { orgID },
    {
      onSuccess: async (_, { project_id: projectID }) => {
        await cache.resetQueries({
          queryKey: getCurrentOrgMembershipQueryKey({ client, path: { orgID } }),
        })
        void invalidateAgentLists(cache, client, orgID, projectID)
        void cache.invalidateQueries({
          queryKey: getOrgOverviewQueryKey({ client, path: { orgID } }),
        })
      },
    },
  )
}
