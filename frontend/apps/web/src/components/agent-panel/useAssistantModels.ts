import { useProjectModelGrants } from '@omnara/react'
import { useEffect } from 'react'

import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'

export function useAssistantModels(
  orgID: string,
  projectID: string,
  { enabled = true, selectedId }: { enabled?: boolean; selectedId?: string | null } = {},
) {
  const query = useProjectModelGrants(orgID, projectID, {
    sort: 'created_at',
    pageSize: 100,
    enabled: enabled && projectID !== '',
  })
  const models = useInfiniteQueryItems(query).filter(
    (item) => item.grant.project_id === projectID && item.supports_tools,
  )
  const selected = models.find((item) => item.model.id === selectedId)
  const needsPage = models.length === 0 || (selectedId != null && selected === undefined)
  const nextCursor = query.data?.pages.at(-1)?.next_cursor
  const { isFetching, isError, fetchNextPage } = query
  useEffect(() => {
    if (enabled && needsPage && nextCursor && !isFetching && !isError) void fetchNextPage()
  }, [enabled, needsPage, nextCursor, isFetching, isError, fetchNextPage])
  return { query, models, selected }
}
