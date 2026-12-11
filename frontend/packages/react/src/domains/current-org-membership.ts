import {
  ApiError,
  type CreateAssistantAgentRequest,
  type GetCurrentOrgMembershipError,
  sdk,
} from '@omnara/sdk'
import {
  getCurrentOrgMembershipOptions,
  getCurrentOrgMembershipQueryKey,
  getCurrentUserOptions,
  getOrgOverviewQueryKey,
  listAgentsQueryKey,
  listOrgAgentsQueryKey,
} from '@omnara/sdk/tanstack'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'

import { useOmnaraClient } from '../omnara-client'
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
      onMutate: () => ({
        userID: cache.getQueryData(me.queryKey)?.user.id,
        membership: cache.getQueryState(queryKey),
      }),
      onSuccess: async (membership, patch, origin) => {
        if (origin.userID && cache.getQueryData(me.queryKey)?.user.id === origin.userID) {
          if (membership.user_id !== origin.userID) {
            await Promise.all([
              cache.resetQueries({ queryKey }),
              cache.resetQueries({ queryKey: me.queryKey }),
            ])
            return
          }
          const before = origin.membership
          const current = cache.getQueryState(queryKey)
          if (before?.data?.user_id === origin.userID && current?.data?.user_id === origin.userID) {
            const sameRead =
              current.data === before.data && current.dataUpdateCount === before.dataUpdateCount
            const target = current.data.assistant?.agent_id
            if (sameRead && current.errorUpdateCount === before.errorUpdateCount) {
              cache.setQueryData(queryKey, membership)
            } else if (
              !accessDenied(current.error) &&
              target !== membership.assistant?.agent_id &&
              (sameRead ||
                (patch.assistant_agent_id !== undefined &&
                  target === before.data.assistant?.agent_id))
            ) {
              await cache.resetQueries({ queryKey })
              return
            }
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
