import { useProjectModelGrants } from '@omnara/react'
import { useEffect } from 'react'

import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'

export function useAssistantModels(orgID: string, projectID: string) {
  const query = useProjectModelGrants(orgID, projectID, {
    sort: 'created_at',
    pageSize: 100,
    enabled: projectID !== '',
  })
  const models = useInfiniteQueryItems(query).filter(
    (item) => item.grant.project_id === projectID && item.supports_tools,
  )
  const { hasNextPage, isFetchingNextPage, isError, fetchNextPage } = query
  useEffect(() => {
    if (models.length === 0 && hasNextPage && !isFetchingNextPage && !isError) void fetchNextPage()
  }, [models.length, hasNextPage, isFetchingNextPage, isError, fetchNextPage])
  return { query, models }
}
