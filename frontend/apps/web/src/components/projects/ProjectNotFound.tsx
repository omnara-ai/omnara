import { useOmnaraClient } from '@omnara/react'
import { ApiError } from '@omnara/sdk'
import { getProjectOptions, listVisibleProjectsInfiniteQueryKey } from '@omnara/sdk/tanstack'
import { useQueries, useQueryClient } from '@tanstack/react-query'
import type { ReactNode } from 'react'

import { Button } from '@/components/ui/button'
import { FullPageSpinner } from '@/components/ui/spinner'
import { useActiveOrg } from '@/lib/use-active-org'
import { useProjectPage } from '@/lib/use-project-page'

export function ProjectNotFound() {
  return (
    <ProjectInOtherOrg>
      <div className="flex h-full flex-col items-center justify-center p-6 text-center">
        <h1 className="type-card-title">Project not found</h1>
        <p className="text-muted-foreground mt-1 max-w-md text-sm">
          This project doesn&rsquo;t exist or you don&rsquo;t have access to it.
        </p>
      </div>
    </ProjectInOtherOrg>
  )
}

export function ProjectInOtherOrg({
  children,
  onSwitch,
}: {
  children: ReactNode
  onSwitch?: () => void
}) {
  const { orgs, activeOrg, setActiveOrgId } = useActiveOrg()
  const { projectId, project, isPending } = useProjectPage()
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  const otherOrgs =
    projectId && !project && !isPending ? orgs.filter((org) => org.id !== activeOrg.id) : []
  const lookups = useQueries({
    queries: otherOrgs.map((org) =>
      getProjectOptions({
        path: { orgID: org.id, projectID: projectId },
        client,
        timeoutMs: 5_000,
      }),
    ),
  })

  const org = otherOrgs.find((_, index) => {
    const lookup = lookups[index]
    const gone = lookup?.error instanceof ApiError && [401, 403, 404].includes(lookup.error.status)
    return lookup?.data && !gone
  })
  if (!org) return lookups.some((lookup) => !lookup.isFetched) ? <FullPageSpinner /> : children

  return (
    <div className="flex h-full flex-col items-center justify-center gap-4 p-6 text-center">
      <h1 className="type-card-title max-w-md wrap-anywhere">
        This project is in the {org.name} organization
      </h1>
      <Button
        className="max-w-full"
        onClick={() => {
          queryClient.removeQueries({
            queryKey: listVisibleProjectsInfiniteQueryKey({ path: { orgID: org.id }, client }),
          })
          setActiveOrgId(org.id)
          onSwitch?.()
        }}
      >
        <span className="truncate">Switch to {org.name}</span>
      </Button>
    </div>
  )
}
