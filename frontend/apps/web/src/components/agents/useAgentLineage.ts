import { useOmnaraClient } from '@omnara/react'
import { type Agent, type GetAgentResponse, sdk } from '@omnara/sdk'
import { getAgentQueryKey } from '@omnara/sdk/tanstack'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useMemo } from 'react'

const maxAncestorDepth = 64

/**
 * Resolves the chain of ancestors from the tree's root down to `agent`'s parent.
 *
 * Each hop is fetched with this query's own abort signal rather than through the
 * shared agent-detail query: other observers of that query (such as the sidebar's
 * Parent link) can cancel it when they unmount, and a hop that fails must fail the
 * lineage rather than promote the last resolved ancestor to root.
 */
export function useAgentLineage(orgId: string, projectId: string, agent: Agent) {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  const parentId = agent.parent_agent_id

  const query = useQuery({
    queryKey: ['agent-lineage', orgId, projectId, parentId],
    enabled: parentId !== undefined,
    queryFn: async ({ signal }) => {
      const ancestors: Agent[] = []
      const visited = new Set<string>()
      let nextParentId: string | undefined = parentId
      while (
        nextParentId !== undefined &&
        !visited.has(nextParentId) &&
        ancestors.length < maxAncestorDepth
      ) {
        signal.throwIfAborted()
        visited.add(nextParentId)
        const path = { orgID: orgId, projectID: projectId, agentID: nextParentId }
        const queryKey = getAgentQueryKey({ path, client })
        let detail = queryClient.getQueryData<GetAgentResponse>(queryKey)
        if (detail === undefined) {
          const { data } = await sdk.getAgent({ path, client, signal })
          detail = data
          queryClient.setQueryData(queryKey, data)
        }
        ancestors.unshift(detail.agent)
        nextParentId = detail.agent.parent_agent_id
      }
      return ancestors
    },
  })

  const ancestors = useMemo(
    () => (parentId === undefined ? [] : (query.data ?? [])),
    [parentId, query.data],
  )
  const lineage = useMemo(() => [...ancestors, agent], [ancestors, agent])
  const rootAgent = ancestors[0] ?? agent
  // A failed refetch keeps the lineage it already resolved.
  const status: 'resolved' | 'pending' | 'error' =
    parentId === undefined || query.data !== undefined
      ? 'resolved'
      : query.isError
        ? 'error'
        : 'pending'

  return {
    rootAgent,
    ancestors,
    lineage,
    status,
    isRetrying: query.isFetching,
    retry: () => {
      void query.refetch()
    },
  }
}
