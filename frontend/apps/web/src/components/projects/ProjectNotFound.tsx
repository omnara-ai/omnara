import { useOmnaraClient } from '@omnara/react'
import { ApiError, type OmnaraClient, sdk } from '@omnara/sdk'
import { listVisibleProjectsInfiniteQueryKey } from '@omnara/sdk/tanstack'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { type ReactNode, useEffect, useState } from 'react'

import { Button } from '@/components/ui/button'
import { FullPageSpinner } from '@/components/ui/spinner'
import { useActiveOrg } from '@/lib/use-active-org'
import { useProjectPage } from '@/lib/use-project-page'

const projectLookupTimeoutMs = 5_000

function ProjectFallback({ loading, incomplete }: { loading: boolean; incomplete: boolean }) {
  const title = incomplete ? 'Could not load project' : 'Project not found'
  return (
    <div className="flex h-full flex-col items-center justify-center p-6 text-center">
      <h1 className="type-card-title">{loading ? 'Still loading project' : title}</h1>
      {loading || incomplete ? (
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
          This project doesn&rsquo;t exist or you don&rsquo;t have access to it.
        </p>
      )}
    </div>
  )
}

function PendingProjectLookup({ children }: { children: ReactNode }) {
  const [expired, setExpired] = useState(false)
  useEffect(() => {
    const timer = setTimeout(() => {
      setExpired(true)
    }, projectLookupTimeoutMs)
    return () => {
      clearTimeout(timer)
    }
  }, [])
  return expired ? children : <FullPageSpinner />
}

export function ProjectNotFound({
  children,
  onSwitch,
}: {
  children?: ReactNode
  onSwitch?: () => void
}) {
  const { orgs, activeOrg, setActiveOrgId } = useActiveOrg()
  const { projectId, project, isPending, isLoadingProjects } = useProjectPage()
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  const orgIds = orgs.map((org) => org.id)
  const queryKey = ['project-org', projectId, orgIds]
  const canSearch = Boolean(projectId && !project && orgs.length > 1)
  const lookup = useQuery({
    queryKey,
    enabled: canSearch && !isPending,
    queryFn: ({ signal }) => {
      const previous = queryClient.getQueryData<string | null>(queryKey)
      const candidates = previous ? [previous] : orgIds.filter((id) => id !== activeOrg.id)
      return findProjectOrg(client, projectId, candidates, signal)
    },
    refetchOnWindowFocus: (query) => Boolean(query.state.data),
    refetchOnReconnect: (query) => query.state.data !== null,
  })

  const checkingActiveOrg = isPending || lookup.data === activeOrg.id
  const loading = checkingActiveOrg ? isLoadingProjects : !lookup.isFetched && lookup.isFetching
  const incomplete = checkingActiveOrg || (canSearch && lookup.data === undefined)
  const fallback = children ?? <ProjectFallback loading={loading} incomplete={incomplete} />
  if (!canSearch && !isPending) return fallback
  if (loading) return <PendingProjectLookup key={projectId}>{fallback}</PendingProjectLookup>
  if (checkingActiveOrg) return fallback
  const org = orgs.find((candidate) => candidate.id === lookup.data)
  if (!org) return fallback

  return (
    <div className="flex h-full flex-col items-center justify-center gap-4 p-6 text-center">
      <h1 className="type-card-title max-w-md wrap-anywhere">
        This project is in the {org.name} organization
      </h1>
      <Button
        className="max-w-full"
        onClick={() => {
          void queryClient.invalidateQueries({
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

async function findProjectOrg(
  client: OmnaraClient,
  projectId: string,
  candidates: string[],
  signal: AbortSignal,
) {
  const queue = candidates.values()
  const stop = new AbortController()
  const requestSignal = AbortSignal.any([signal, stop.signal])
  const deadline = Date.now() + projectLookupTimeoutMs
  let stopScheduling = false
  let failure: Error | undefined

  async function search() {
    for (const orgID of queue) {
      if (requestSignal.aborted || stopScheduling) break
      const timeoutMs = deadline - Date.now()
      if (timeoutMs <= 0) {
        failure ??= new Error('Project lookup timed out')
        break
      }
      try {
        await sdk.getProject({
          client,
          path: { orgID, projectID: projectId },
          signal: requestSignal,
          timeoutMs,
          maxRetries: candidates.length === 1 ? 1 : 0,
        })
        stop.abort()
        return orgID
      } catch (error) {
        if (error instanceof ApiError) {
          if (error.status === 401 || error.status === 429) stopScheduling = true
          if ([401, 403, 404].includes(error.status)) continue
        }
        failure = error instanceof Error ? error : new Error(String(error))
      }
    }
    return null
  }

  const results = await Promise.all(Array.from({ length: 4 }, search))
  const match = results.find(Boolean)
  if (!match && failure) throw failure
  return match ?? null
}
