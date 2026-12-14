import { useProjects } from '@omnara/react'
import { useParams } from '@tanstack/react-router'
import { useEffect } from 'react'

import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'
import { useActiveOrg } from '@/lib/use-active-org'

export function useProjectPage() {
  const { activeOrg } = useActiveOrg()
  const projectId = useParams({ strict: false }).projectId ?? ''
  const projectsQuery = useProjects(activeOrg.id)
  const project = useInfiniteQueryItems(projectsQuery).find(
    (candidate) => candidate.id === projectId,
  )
  const { fetchNextPage, fetchStatus, hasNextPage, isFetchNextPageError } = projectsQuery
  const isPending = projectId !== '' && !project && hasNextPage

  useEffect(() => {
    if (!isPending || isFetchNextPageError || fetchStatus !== 'idle') return
    void fetchNextPage()
  }, [fetchNextPage, fetchStatus, isFetchNextPageError, isPending])

  const initialRefresh = fetchStatus === 'fetching' && !projectsQuery.isFetchedAfterMount
  return {
    activeOrg,
    projectId,
    project,
    isPending,
    isLoadingProjects:
      !projectsQuery.isError && fetchStatus !== 'paused' && (isPending || initialRefresh),
  }
}
