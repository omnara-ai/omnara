import { ApiError, type CreateAssistantAgentRequest, sdk } from '@omnara/sdk'
import {
  getCurrentOrgMembershipOptions,
  getCurrentOrgMembershipQueryKey,
  getCurrentUserQueryKey,
  getOrgOverviewQueryKey,
  listAgentsQueryKey,
  listOrgAgentsQueryKey,
} from '@omnara/sdk/tanstack'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'

import { useOmnaraClient } from '../omnara-client'
import { useScopedMutation } from './scoped-mutation'

export function useCurrentOrgMembership(orgID: string) {
  const client = useOmnaraClient()
  return useQuery({
    ...getCurrentOrgMembershipOptions({ client, path: { orgID } }),
    refetchInterval: ({ state }) => {
      if (state.error instanceof ApiError && [401, 403, 404].includes(state.error.status))
        return false
      return state.data?.assistant_setup_pending ? 5_000 : false
    },
  })
}

export function useUpdateCurrentOrgMembership(orgID: string) {
  const client = useOmnaraClient()
  const cache = useQueryClient()
  const { queryKey } = getCurrentOrgMembershipOptions({ client, path: { orgID } })
  return useScopedMutation(
    sdk.updateCurrentOrgMembership,
    { orgID },
    {
      onMutate: () => cache.getQueryState(queryKey),
      onSuccess: async (membership, _patch, before) => {
        const current = cache.getQueryState(queryKey)
        if (before?.data && current?.data?.user_id === before.data.user_id) {
          if (membership.user_id !== before.data.user_id) {
            await Promise.all([
              cache.resetQueries({ queryKey }),
              cache.invalidateQueries({ queryKey: getCurrentUserQueryKey({ client }) }),
            ])
            return
          }
          if (
            current.data === before.data &&
            current.dataUpdateCount === before.dataUpdateCount &&
            current.errorUpdateCount === before.errorUpdateCount
          )
            cache.setQueryData(queryKey, membership)
        }
        await cache.invalidateQueries({ queryKey })
      },
    },
  )
}

export function useCreateAssistantAgent(orgID: string) {
  const client = useOmnaraClient()
  const cache = useQueryClient()
  return useMutation({
    mutationFn: async ({
      idempotencyKey,
      ...body
    }: CreateAssistantAgentRequest & { idempotencyKey: string }) =>
      (
        await sdk.createAssistantAgent({
          client,
          path: { orgID },
          body,
          headers: { 'Idempotency-Key': idempotencyKey },
        })
      ).data,
    onSuccess: async (_, { project_id: projectID }) => {
      await cache.resetQueries({
        queryKey: getCurrentOrgMembershipQueryKey({ client, path: { orgID } }),
      })
      void cache.invalidateQueries({
        queryKey: listAgentsQueryKey({ client, path: { orgID, projectID } }),
      })
      void cache.invalidateQueries({ queryKey: listOrgAgentsQueryKey({ client, path: { orgID } }) })
      void cache.invalidateQueries({
        queryKey: getOrgOverviewQueryKey({ client, path: { orgID } }),
      })
    },
  })
}
