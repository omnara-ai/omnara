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
  const { fetchNextPage, hasNextPage, fetchStatus, isError } = projectsQuery
  const pending = Boolean(projectId && !project && hasNextPage && !isError)

  useEffect(() => {
    if (pending && fetchStatus === 'idle') void fetchNextPage({ cancelRefetch: false })
  }, [fetchNextPage, fetchStatus, pending])

  return {
    activeOrg,
    projectId,
    project,
    isPending: pending && fetchStatus !== 'paused',
    listUnavailable: isError || fetchStatus === 'paused',
    isRefreshing: projectsQuery.isRefetching,
    isMissing:
      !project && !hasNextPage && !isError && fetchStatus === 'idle' && !projectsQuery.isStale,
  }
}
