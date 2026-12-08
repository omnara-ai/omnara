import { useAgentQuery, type useCurrentOrgMembership, useVisibleProjectsList } from '@omnara/react'
import { ApiError, type MemberAssistant } from '@omnara/sdk'
import { useEffect } from 'react'

import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'

import { useReadableAssistantData } from './useReadableAssistantData'

export function useAssistantDetails(
  orgID: string,
  assistant: MemberAssistant | null,
  refreshMembership: ReturnType<typeof useCurrentOrgMembership>['refetch'],
) {
  const projectID = assistant?.project_id
  const agentID = assistant?.agent_id
  const agentQuery = useAgentQuery(orgID, projectID ?? '', agentID)
  const agent = useReadableAssistantData(agentQuery)
  const { error, isPending } = agentQuery
  const gone = error instanceof ApiError && [401, 403, 404].includes(error.status)
  useEffect(() => {
    if (gone) void refreshMembership({ cancelRefetch: false })
  }, [gone, agentID, refreshMembership])

  const query = useVisibleProjectsList(orgID, { enabled: projectID != null })
  const data = useReadableAssistantData(query)
  const project = useInfiniteQueryItems({ data }).find((item) => item.id === projectID)
  const needsNextPage =
    projectID != null && project == null ? data?.pages.at(-1)?.next_cursor : null
  const { isFetching, isError, fetchNextPage } = query
  useEffect(() => {
    if (needsNextPage != null && !isFetching && !isError)
      void fetchNextPage({ cancelRefetch: false })
  }, [needsNextPage, isFetching, isError, fetchNextPage])
  return { agent, project, error, isPending, refetch: agentQuery.refetch }
}
