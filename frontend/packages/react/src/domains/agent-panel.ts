import { type CreateAssistantAgentRequest, sdk, type UpdateAgentPanelRequest } from '@omnara/sdk'
import {
  getAgentPanelOptions,
  getAgentPanelQueryKey,
  getOrgOverviewQueryKey,
  listAgentsQueryKey,
  listOrgAgentsQueryKey,
} from '@omnara/sdk/tanstack'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'

import { useOmnaraClient } from '../omnara-client'

export function useAgentPanel(orgID: string, orgCreatedAt?: string) {
  const client = useOmnaraClient()
  return useQuery({
    ...getAgentPanelOptions({ client, path: { orgID } }),
    refetchInterval: (query) =>
      query.state.data?.state === 'empty' &&
      orgCreatedAt != null &&
      Date.now() - Date.parse(orgCreatedAt) < 120_000
        ? 5_000
        : false,
  })
}

export function useUpdateAgentPanel(orgID: string) {
  const client = useOmnaraClient()
  const cache = useQueryClient()
  return useMutation({
    mutationFn: async (body: UpdateAgentPanelRequest) =>
      (await sdk.updateAgentPanel({ client, path: { orgID }, body })).data,
    onSuccess: () =>
      cache.invalidateQueries({ queryKey: getAgentPanelQueryKey({ client, path: { orgID } }) }),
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
    onSuccess: async (_result, { project_id: projectID }) => {
      await Promise.all(
        [
          getAgentPanelQueryKey({ client, path: { orgID } }),
          listAgentsQueryKey({ client, path: { orgID, projectID } }),
          listOrgAgentsQueryKey({ client, path: { orgID } }),
          getOrgOverviewQueryKey({ client, path: { orgID } }),
        ].map((queryKey) => cache.invalidateQueries({ queryKey })),
      )
    },
  })
}
