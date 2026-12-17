import { useOmnaraClient } from '@omnara/react'
import { ApiError } from '@omnara/sdk'
import { listVisibleProjectsInfiniteQueryKey } from '@omnara/sdk/tanstack'
import { zProjectId } from '@omnara/sdk/zod'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import type { PropsWithChildren } from 'react'

import { Button } from '@/components/ui/button'
import { findProjectOrg } from '@/lib/find-project-org'
import { useActiveOrg } from '@/lib/use-active-org'
import { useProjectPage } from '@/lib/use-project-page'

export function ProjectNotFound({
  children,
  onSwitch,
}: PropsWithChildren<{ onSwitch?: () => void }>) {
  const { orgs, setActiveOrgId } = useActiveOrg()
  const { activeOrg, projectId, project, isPending, isMissing, isRefreshing, listUnavailable } =
    useProjectPage()
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  const listKey = (orgID: string) =>
    listVisibleProjectsInfiniteQueryKey({ path: { orgID }, client })
  const orgIds = orgs.map((org) => org.id).filter((id) => id !== activeOrg.id)
  const canSearch = !project && orgIds.length > 0 && zProjectId.safeParse(projectId).success
  const lookup = useQuery({
    queryKey: ['project-org', projectId, activeOrg.id, [...orgIds].sort()],
    queryFn: async ({ signal }) => {
      try {
        return await findProjectOrg(client, projectId, orgIds, signal)
      } catch (error) {
        if (error instanceof ApiError && error.status === 401) {
          void queryClient.invalidateQueries({
            queryKey: listKey(activeOrg.id),
            refetchType: 'none',
          })
        }
        throw error
      }
    },
    enabled: ({ state }) =>
      canSearch &&
      isMissing &&
      (state.status === 'pending' ||
        (state.error instanceof ApiError && state.error.status === 401)),
    gcTime: 0,
  })

  const org = orgs.find((candidate) => candidate.id === lookup.data)
  if (!org || project) {
    const checking =
      isPending || lookup.isFetching || (isRefreshing && canSearch && !lookup.isFetched)
    if (children && (!canSearch || !checking)) return children

    const unavailable = lookup.isError || lookup.isPaused || (listUnavailable && !lookup.isFetched)
    return <ProjectFallback checking={checking} unavailable={unavailable} />
  }

  return (
    <div className="flex h-full flex-col items-center justify-center gap-4 p-6 text-center">
      <h1 className="type-card-title max-w-md wrap-anywhere">
        This project is in the {org.name} organization
      </h1>
      <Button
        className="max-w-full"
        onClick={() => {
          void queryClient.invalidateQueries({ queryKey: listKey(org.id), refetchType: 'all' })
          setActiveOrgId(org.id)
          onSwitch?.()
        }}
      >
        <span className="truncate">Switch to {org.name}</span>
      </Button>
    </div>
  )
}

function ProjectFallback({ checking, unavailable }: { checking: boolean; unavailable: boolean }) {
  const title = unavailable ? 'Could not load project' : 'Project not found'
  return (
    <div className="flex h-full flex-col items-center justify-center p-6 text-center">
      <h1 className="type-card-title">{checking ? 'Checking project…' : title}</h1>
      {checking || unavailable ? (
        <Button
          className="mt-4"
          variant="outline"
          onClick={() => {
            window.location.reload()
          }}
        >
          Reload
        </Button>
      ) : (
        <p className="text-muted-foreground mt-1 max-w-md text-sm">
          This project isn&rsquo;t available in this organization.
        </p>
      )}
    </div>
  )
}
