import { useOrgAgents, useVisibleProjectsList } from '@omnara/react'
import type { CurrentOrgMembership, CurrentUserOrg, VisibleProject } from '@omnara/sdk'
import { use, useState } from 'react'

import { Button } from '@/components/ui/button'
import { Field, FieldLabel } from '@/components/ui/field'
import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'

import { AssistantSetupExpanded } from './assistant-launch-context'
import { AssistantCreateForm } from './AssistantCreateForm'
import { AssistantStatus } from './AssistantIntro'
import { ProjectPicker, useAssistantChoice } from './pickers'
import type { useAssistantSetup } from './useAssistantSetup'

export function AgentPanelSetup({
  org,
  membership,
  actions,
  preferredProjectID,
}: {
  org: CurrentUserOrg
  membership: CurrentOrgMembership
  actions: ReturnType<typeof useAssistantSetup>
  preferredProjectID?: string
}) {
  const { create, update, attempt, pending, reset } = actions
  const connected = membership.assistant != null
  const [creating, setCreating] = useState(!connected || attempt != null)
  const [draft, setDraft] = useState({
    projectID: attempt?.project_id ?? preferredProjectID,
    modelID: attempt?.model_id,
  })
  const projectsQuery = useVisibleProjectsList(org.id, { enabled: use(AssistantSetupExpanded) })
  const projects = useInfiniteQueryItems(projectsQuery)
  const choice = useAssistantChoice(projects, projectsQuery, {
    itemID: (project) => project.id,
    eligible: (project) => project.access.can_operate,
    id: attempt?.project_id ?? draft.projectID,
    onChange: (projectID) => {
      setDraft({ projectID, modelID: undefined })
      reset()
    },
  })
  const project = choice.value
  const error = update.isIdle && (!connected || creating) ? create.error : update.error
  const provisioning = !connected && membership.assistant_setup_pending
  function select(agentID: string | null) {
    update.mutate({ assistant_agent_id: agentID })
  }
  const projectField = (
    <Field className="min-w-0">
      <FieldLabel htmlFor="panel-project">Project</FieldLabel>
      <ProjectPicker
        id="panel-project"
        items={choice.options}
        query={projectsQuery}
        value={project}
        clearable={false}
        disabled={pending}
        onValueChange={choice.onValueChange}
      />
    </Field>
  )
  function creationFields() {
    if (choice.loading) return provisioning ? null : <AssistantStatus>Loading…</AssistantStatus>
    if (choice.empty)
      return (
        <p className="text-muted-foreground text-sm">
          You need a project where you can launch agents.
        </p>
      )
    if (project == null) return projectField
    return (
      <AssistantCreateForm
        org={org}
        project={project}
        projectField={projectField}
        modelID={attempt?.model_id ?? draft.modelID}
        onModelChange={(modelID) => {
          setDraft({ projectID: project.id, modelID })
          create.reset()
        }}
        actions={actions}
        quiet={provisioning}
      />
    )
  }
  const creation = (
    <>
      {provisioning && <AssistantStatus>Setting up your default assistant…</AssistantStatus>}
      {creationFields()}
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
    poll: false,
    preloadOnly: !use(AssistantSetupExpanded),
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
