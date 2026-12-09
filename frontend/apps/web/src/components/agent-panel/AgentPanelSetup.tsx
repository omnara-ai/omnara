import {
  type useCreateAssistantAgent,
  useOrgAgents,
  useUpdateCurrentOrgMembership,
  useVisibleProjectsList,
} from '@omnara/react'
import type { CurrentOrgMembership, CurrentUserOrg, VisibleProject } from '@omnara/sdk'
import { useEffect, useState } from 'react'

import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'
import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'

import { AssistantCreateForm } from './AssistantCreateForm'
import { AssistantStatus } from './AssistantIntro'
import { ProjectPicker, useAssistantChoice } from './pickers'

export function AgentPanelSetup({
  org,
  membership,
  create,
  preferredProjectID,
}: {
  org: CurrentUserOrg
  membership: CurrentOrgMembership
  create: ReturnType<typeof useCreateAssistantAgent>
  preferredProjectID?: string
}) {
  const update = useUpdateCurrentOrgMembership(org.id)
  const connected = membership.assistant != null
  const unfinished = create.isSuccess ? undefined : create.variables
  const [creating, setCreating] = useState(!connected || unfinished != null)
  const projectsQuery = useVisibleProjectsList(org.id, {})
  const projects = useInfiniteQueryItems(projectsQuery)
  const operable = projects.filter((project) => project.access.can_operate)
  const choice = useAssistantChoice(
    operable,
    projectsQuery,
    (item) => item.id,
    unfinished?.project_id,
    reset,
    preferredProjectID,
  )
  const project = choice.value
  const restoreProject = unfinished != null && project == null
  const { hasNextPage, isFetching, isError, fetchNextPage } = projectsQuery
  useEffect(() => {
    if (restoreProject && hasNextPage && !isFetching && !isError) void fetchNextPage()
  }, [restoreProject, hasNextPage, isFetching, isError, fetchNextPage])
  const pending = create.isPending || update.isPending
  const error = update.isIdle && (!connected || creating) ? create.error : update.error
  const provisioning = !connected && membership.assistant_setup_pending
  function reset() {
    create.reset()
    update.reset()
  }
  function select(agentID: string | null) {
    update.mutate({ assistant_agent_id: agentID })
  }
  function step() {
    if (projectsQuery.isPending)
      return provisioning ? null : <AssistantStatus>Loading…</AssistantStatus>
    if (project == null)
      return projectsQuery.isSuccess && !projectsQuery.hasNextPage && operable.length === 0 ? (
        <p className="text-muted-foreground text-sm">
          You need a project where you can launch agents.
        </p>
      ) : null
    return (
      <AssistantCreateForm
        key={project.id}
        org={org}
        project={project}
        create={create}
        disabled={pending}
        quiet={provisioning}
        onBeforeCreate={() => {
          update.reset()
        }}
      />
    )
  }
  const creation = (
    <>
      {provisioning && <AssistantStatus>Setting up your default assistant…</AssistantStatus>}
      {choice.showPicker && (
        <div className="space-y-2">
          <Label htmlFor="panel-project">Project</Label>
          <ProjectPicker
            id="panel-project"
            items={operable}
            query={projectsQuery}
            value={project}
            clearable={false}
            disabled={pending}
            onValueChange={choice.onValueChange}
          />
        </div>
      )}
      {step()}
    </>
  )
  const failure = error != null && (
    <p role="alert" className="text-destructive text-sm">
      {error.message}
    </p>
  )
  if (!connected)
    return (
      <>
        {creation}
        {failure}
        <AssistantHistory
          orgID={org.id}
          projects={projects}
          disabled={pending}
          onSelect={select}
          heading="Connect existing"
        />
      </>
    )
  return (
    <div className="flex min-h-0 flex-col gap-4 overflow-y-auto p-4 [&>button]:self-start">
      <div className="flex gap-2" role="group" aria-label="Assistant setup">
        {[true, false].map((mode) => (
          <Button
            key={String(mode)}
            size="sm"
            variant={mode === creating ? 'secondary' : 'outline'}
            aria-pressed={mode === creating}
            disabled={pending}
            onClick={() => {
              if (mode === creating) return
              setCreating(mode)
              update.reset()
            }}
          >
            {mode ? 'Create new' : 'Connect existing'}
          </Button>
        ))}
      </div>
      {creating ? (
        creation
      ) : (
        <AssistantHistory
          orgID={org.id}
          projects={projects}
          selectedID={membership.assistant?.agent_id}
          disabled={pending}
          onSelect={select}
        />
      )}
      <div className="border-t pt-3">
        <Button
          variant="outline"
          size="sm"
          disabled={pending}
          onClick={() => {
            select(null)
          }}
        >
          Disconnect
        </Button>
      </div>
      {failure}
    </div>
  )
}

function AssistantHistory({
  orgID,
  projects,
  selectedID,
  disabled,
  onSelect,
  heading,
}: {
  orgID: string
  projects: VisibleProject[]
  selectedID?: string
  disabled: boolean
  onSelect: (agentID: string) => void
  heading?: string
}) {
  const query = useOrgAgents(orgID, {
    filters: { omnara_assistants_only: true },
    sort: '-updated_at',
  })
  const agents = useInfiniteQueryItems(query)
  if (heading != null && query.isSuccess && !query.hasNextPage && agents.length === 0) return null
  return (
    <section
      aria-label={heading ?? 'Assistant history'}
      className={heading == null ? 'space-y-2' : 'mt-2 space-y-3 border-t pt-6 text-left'}
    >
      {heading != null && <h2 className="type-label">{heading}</h2>}
      {query.isPending && <p className="text-muted-foreground text-sm">Loading assistants…</p>}
      {query.isError && (
        <Button size="sm" variant="outline" onClick={() => void query.refetch()}>
          Retry loading assistants
        </Button>
      )}
      {query.isSuccess && agents.length === 0 && (
        <p className="text-muted-foreground text-sm">No assistants in your projects yet.</p>
      )}
      {agents.map((agent) => (
        <button
          key={agent.id}
          type="button"
          aria-pressed={agent.id === selectedID}
          disabled={disabled || agent.id === selectedID}
          className="hover:bg-muted flex w-full flex-col rounded-md border px-3 py-2 text-left disabled:opacity-60"
          onClick={() => {
            onSelect(agent.id)
          }}
        >
          <span className="text-sm font-medium">{agent.name || 'Omnara assistant'}</span>
          <span className="text-muted-foreground text-xs">
            {projects.find((project) => project.id === agent.project_id)?.name ?? agent.project_id}{' '}
            · {agent.id}
          </span>
        </button>
      ))}
      {query.hasNextPage && (
        <Button
          size="sm"
          variant="outline"
          loading={query.isFetchingNextPage}
          disabled={query.isFetchingNextPage}
          onClick={() => void query.fetchNextPage()}
        >
          Load more assistants
        </Button>
      )}
    </section>
  )
}
