import { type SecretOwnerScope, useVisibleProjectsList } from '@omnara/react'
import type { VisibleProject } from '@omnara/sdk'
import { Link, useLocation, useNavigate } from '@tanstack/react-router'
import { useState } from 'react'

import { ChevronDown, Folder } from '@/components/icons'
import { CreateSecretDialog } from '@/components/org/CreateSecretDialog'
import { SecretsHeader, SecretsSection } from '@/components/overview/SecretsSection'
import { NewProjectButton } from '@/components/projects/NewProjectButton'
import { Button } from '@/components/ui/button'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { Empty, EmptyContent, EmptyDescription, EmptyHeader } from '@/components/ui/empty'
import { Spinner } from '@/components/ui/spinner'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'
import { canManageOrg } from '@/lib/permissions'
import { useActiveOrg } from '@/lib/use-active-org'

type SecretsOwnerTab = 'user' | 'organization' | 'project'

function parseSecretsOwnerTab(ownerParam: string | null): SecretsOwnerTab {
  if (ownerParam === 'organization' || ownerParam === 'project') return ownerParam
  return 'user'
}

function secretsTabHref(owner: string) {
  if (owner === 'organization') return '/secrets?owner=organization'
  if (owner === 'project') return '/secrets?owner=project'
  return '/secrets'
}

function emptyProjectsMessage(hasVisibleProjects: boolean, canCreateProject: boolean) {
  if (hasVisibleProjects) {
    return 'You don’t have permission to view secrets in any projects.'
  }
  if (canCreateProject) {
    return 'No projects yet. Create a project to manage project secrets.'
  }
  return 'There are no projects whose secrets you can view.'
}

function ProjectSecretsEmpty({
  orgId,
  hasVisibleProjects,
  canCreateProject,
  hasNextPage,
  isFetchingNextPage,
  nextPageFailed,
  onLoadMore,
}: {
  orgId: string
  hasVisibleProjects: boolean
  canCreateProject: boolean
  hasNextPage: boolean
  isFetchingNextPage: boolean
  nextPageFailed: boolean
  onLoadMore: () => void
}) {
  if (hasNextPage) {
    return (
      <Empty className="rounded-xl border">
        <EmptyHeader>
          <EmptyDescription>
            {nextPageFailed
              ? 'Couldn’t load more projects.'
              : 'No projects whose secrets you can view on the loaded pages yet.'}
          </EmptyDescription>
        </EmptyHeader>
        <EmptyContent>
          <Button size="sm" variant="outline" disabled={isFetchingNextPage} onClick={onLoadMore}>
            {isFetchingNextPage ? 'Loading…' : nextPageFailed ? 'Retry' : 'Load more projects'}
          </Button>
        </EmptyContent>
      </Empty>
    )
  }

  return (
    <Empty className="rounded-xl border">
      <EmptyHeader>
        <EmptyDescription>
          {emptyProjectsMessage(hasVisibleProjects, canCreateProject)}
        </EmptyDescription>
      </EmptyHeader>
      {canCreateProject && (
        <EmptyContent>
          <NewProjectButton orgId={orgId} label="Create a project" />
        </EmptyContent>
      )}
    </Empty>
  )
}

function ProjectSecretsPicker({
  projects,
  hasNextPage,
  isFetchingNextPage,
  nextPageFailed,
  onLoadMore,
}: {
  projects: VisibleProject[]
  hasNextPage: boolean
  isFetchingNextPage: boolean
  nextPageFailed: boolean
  onLoadMore: () => void
}) {
  const loadMoreLabel = isFetchingNextPage
    ? 'Loading…'
    : nextPageFailed
      ? 'Retry loading more'
      : 'Load more projects'

  return (
    <Empty className="rounded-xl border">
      <EmptyHeader>
        <EmptyDescription>Select a project to see its secrets</EmptyDescription>
      </EmptyHeader>
      <EmptyContent>
        <DropdownMenu>
          <DropdownMenuTrigger asChild>
            <Button size="sm">
              Select project
              <ChevronDown aria-hidden="true" />
            </Button>
          </DropdownMenuTrigger>
          <DropdownMenuContent className="max-h-72 min-w-56" align="center">
            <DropdownMenuLabel className="text-muted-foreground text-xs">
              Choose a project
            </DropdownMenuLabel>
            {projects.map((project) => (
              <DropdownMenuItem key={project.id} asChild className="gap-2">
                <Link to="/projects/$projectId/secrets" params={{ projectId: project.id }}>
                  <Folder />
                  <span className="truncate">{project.name}</span>
                </Link>
              </DropdownMenuItem>
            ))}
            {hasNextPage && (
              <>
                <DropdownMenuSeparator />
                {nextPageFailed && (
                  <p className="text-destructive px-2 py-1 text-xs">
                    Couldn&rsquo;t load more projects.
                  </p>
                )}
                <DropdownMenuItem
                  disabled={isFetchingNextPage}
                  onSelect={(event) => {
                    event.preventDefault()
                    onLoadMore()
                  }}
                >
                  {loadMoreLabel}
                </DropdownMenuItem>
              </>
            )}
          </DropdownMenuContent>
        </DropdownMenu>
        {nextPageFailed && (
          <div className="text-muted-foreground flex items-center gap-2 text-xs">
            <span>Couldn&rsquo;t load more projects.</span>
            <Button size="sm" variant="outline" disabled={isFetchingNextPage} onClick={onLoadMore}>
              {isFetchingNextPage ? 'Loading…' : 'Retry'}
            </Button>
          </div>
        )}
      </EmptyContent>
    </Empty>
  )
}

function ProjectSecretsTab({
  orgId,
  canCreateProject,
}: {
  orgId: string
  canCreateProject: boolean
}) {
  const projectsQuery = useVisibleProjectsList(orgId)
  const allProjects = useInfiniteQueryItems(projectsQuery)
  const projects = allProjects.filter((project) => project.access.can_manage)
  const { hasNextPage, isError, isFetching, isFetchingNextPage, isFetchNextPageError, isPending } =
    projectsQuery
  const nextPageFailed = hasNextPage && (isFetchNextPageError || isError)
  const loadMore = () => {
    void projectsQuery.fetchNextPage()
  }

  if (isPending) {
    return (
      <Empty className="rounded-xl border">
        <EmptyHeader>
          <EmptyDescription className="inline-flex items-center gap-2">
            <Spinner className="size-4" />
            Loading projects…
          </EmptyDescription>
        </EmptyHeader>
      </Empty>
    )
  }

  if (isError && !projectsQuery.data) {
    return (
      <Empty className="rounded-xl border">
        <EmptyHeader>
          <EmptyDescription>Couldn&rsquo;t load projects.</EmptyDescription>
        </EmptyHeader>
        <EmptyContent>
          <Button
            size="sm"
            variant="outline"
            disabled={isFetching}
            onClick={() => {
              void projectsQuery.refetch()
            }}
          >
            {isFetching ? 'Loading…' : 'Retry'}
          </Button>
        </EmptyContent>
      </Empty>
    )
  }

  if (projects.length === 0) {
    return (
      <ProjectSecretsEmpty
        orgId={orgId}
        hasVisibleProjects={allProjects.length > 0}
        canCreateProject={canCreateProject}
        hasNextPage={hasNextPage}
        isFetchingNextPage={isFetchingNextPage}
        nextPageFailed={nextPageFailed}
        onLoadMore={loadMore}
      />
    )
  }

  const [onlyProject] = projects
  if (onlyProject && projects.length === 1 && !hasNextPage) {
    return (
      <Empty className="rounded-xl border">
        <EmptyHeader>
          <EmptyDescription>Select a project to see its secrets</EmptyDescription>
        </EmptyHeader>
        <EmptyContent>
          <Button asChild size="sm" className="max-w-full">
            <Link to="/projects/$projectId/secrets" params={{ projectId: onlyProject.id }}>
              <Folder className="shrink-0" />
              <span className="truncate">Open {onlyProject.name}</span>
            </Link>
          </Button>
        </EmptyContent>
      </Empty>
    )
  }

  return (
    <ProjectSecretsPicker
      projects={projects}
      hasNextPage={hasNextPage}
      isFetchingNextPage={isFetchingNextPage}
      nextPageFailed={nextPageFailed}
      onLoadMore={loadMore}
    />
  )
}

export function SecretsPage() {
  const { activeOrg } = useActiveOrg()
  const navigate = useNavigate()
  const ownerParam = useLocation({
    select: (location) => new URLSearchParams(location.searchStr).get('owner'),
  })
  const owner = parseSecretsOwnerTab(ownerParam)
  const [createOpenFor, setCreateOpenFor] = useState<'user' | 'organization' | null>(null)
  const canCreateOrgSecret = canManageOrg(activeOrg.role)
  const createOwner: SecretOwnerScope | null =
    owner === 'user'
      ? { kind: 'user' }
      : owner === 'organization' && canCreateOrgSecret
        ? { kind: 'org' }
        : null
  const createOpen = createOpenFor === owner && createOwner !== null

  const openCreateDialog = () => {
    if (owner === 'user' || owner === 'organization') {
      setCreateOpenFor(owner)
    }
  }

  return (
    <div className="mx-auto flex w-full max-w-5xl flex-col gap-8">
      <Tabs
        value={owner}
        onValueChange={(nextOwner) => {
          void navigate({ href: secretsTabHref(nextOwner) })
        }}
        className="gap-3"
      >
        <SecretsHeader>
          <TabsList aria-label="Secret owner">
            <TabsTrigger value="user">User</TabsTrigger>
            <TabsTrigger value="organization">Organization</TabsTrigger>
            <TabsTrigger value="project">Project</TabsTrigger>
          </TabsList>
          {createOwner && (
            <Button size="sm" onClick={openCreateDialog}>
              New secret
            </Button>
          )}
        </SecretsHeader>
        <TabsContent value="user">
          <SecretsSection owner={{ kind: 'user' }} showHeader={false} onCreate={openCreateDialog} />
        </TabsContent>
        <TabsContent value="organization">
          <SecretsSection showHeader={false} onCreate={openCreateDialog} />
        </TabsContent>
        <TabsContent value="project">
          <ProjectSecretsTab orgId={activeOrg.id} canCreateProject={canCreateOrgSecret} />
        </TabsContent>
      </Tabs>
      {createOwner && (
        <CreateSecretDialog
          key={createOwner.kind}
          open={createOpen}
          onOpenChange={(nextOpen) => {
            setCreateOpenFor(
              nextOpen && (owner === 'user' || owner === 'organization') ? owner : null,
            )
          }}
          orgId={activeOrg.id}
          owner={createOwner}
        />
      )}
    </div>
  )
}
