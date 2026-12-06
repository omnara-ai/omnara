import {
  ApiError,
  type CreateAssistantAgentRequest,
  sdk,
  type UpdateAgentPanelRequest,
} from '@omnara/sdk'
import {
  getAgentPanelOptions,
  getAgentPanelQueryKey,
  getOrgOverviewQueryKey,
  listAgentsQueryKey,
  listOrgAgentsQueryKey,
} from '@omnara/sdk/tanstack'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'

import { useOmnaraClient } from '../omnara-client'

export function useAgentPanel(orgID: string) {
  const client = useOmnaraClient()
  return useQuery({
    ...getAgentPanelOptions({ client, path: { orgID } }),
    refetchInterval: ({ state }) => {
      if (state.error instanceof ApiError && [401, 403, 404].includes(state.error.status))
        return false
      return state.data?.state === 'provisioning' ? 5_000 : false
    },
  })
}

export function useUpdateAgentPanel(orgID: string) {
  const client = useOmnaraClient()
  const cache = useQueryClient()
  return useMutation({
    mutationFn: async (body: UpdateAgentPanelRequest) =>
      (await sdk.updateAgentPanel({ client, path: { orgID }, body })).data,
    onSuccess: (panel) => {
      const queryKey = getAgentPanelQueryKey({ client, path: { orgID } })
      cache.setQueryData(queryKey, panel)
      return cache.invalidateQueries({ queryKey })
    },
  })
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
    onSuccess: async ({ panel }, { project_id: projectID }) => {
      const panelKey = getAgentPanelQueryKey({ client, path: { orgID } })
      cache.setQueryData(panelKey, panel)
      await Promise.all(
        [
          panelKey,
          listAgentsQueryKey({ client, path: { orgID, projectID } }),
          listOrgAgentsQueryKey({ client, path: { orgID } }),
          getOrgOverviewQueryKey({ client, path: { orgID } }),
        ].map((queryKey) => cache.invalidateQueries({ queryKey })),
      )
    },
  })
}
