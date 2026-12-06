import {
  useCreateAssistantAgent,
  useOrgAgents,
  useUpdateAgentPanel,
  useVisibleProjectsList,
} from '@omnara/react'
import type { AgentPanel, CurrentUserOrg, VisibleProject } from '@omnara/sdk'
import { useState } from 'react'

import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'
import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'

import { AssistantCreateForm } from './AssistantCreateForm'
import { ProjectPicker } from './pickers'

export function AgentPanelSetup({ org, panel }: { org: CurrentUserOrg; panel: AgentPanel }) {
  const create = useCreateAssistantAgent(org.id)
  const update = useUpdateAgentPanel(org.id)
  const [creating, setCreating] = useState(panel.selection == null)
  const [projectID, setProjectID] = useState('')
  const projectsQuery = useVisibleProjectsList(org.id, {})
  const projects = useInfiniteQueryItems(projectsQuery)
  const operable = projects.filter((project) => project.access.can_operate)
  const project = operable.find((item) => item.id === projectID) ?? operable[0] ?? null
  const pending = create.isPending || update.isPending
  const error = create.error ?? update.error
  function reset() {
    create.reset()
    update.reset()
  }
  return (
    <div className="space-y-4 overflow-y-auto p-4">
      <div className="flex gap-2" role="group" aria-label="Assistant setup">
        {[true, false].map((mode) => (
          <Button
            key={String(mode)}
            size="sm"
            variant={mode === creating ? 'secondary' : 'outline'}
            aria-pressed={mode === creating}
            disabled={pending}
            onClick={() => {
              setCreating(mode)
              reset()
            }}
          >
            {mode ? 'Create new' : 'Connect existing'}
          </Button>
        ))}
      </div>
      {creating ? (
        <>
          <div className="space-y-2">
            <Label htmlFor="panel-project">Project</Label>
            <ProjectPicker
              id="panel-project"
              items={operable}
              query={projectsQuery}
              value={project}
              clearable={false}
              disabled={pending}
              onValueChange={(item) => {
                setProjectID(item?.id ?? '')
                reset()
              }}
            />
          </div>
          {project != null ? (
            <AssistantCreateForm
              key={project.id}
              orgID={org.id}
              project={project}
              create={create}
              disabled={pending}
            />
          ) : (
            projectsQuery.isSuccess &&
            !projectsQuery.hasNextPage && (
              <p className="text-muted-foreground text-sm">
                You need a project where you can launch agents.
              </p>
            )
          )}
        </>
      ) : (
        <AssistantHistory
          orgID={org.id}
          projects={projects}
          selectedID={panel.selection?.agent_id}
          update={update}
        />
      )}
      {panel.selection != null && (
        <div className="border-t pt-3">
          <Button
            variant="outline"
            size="sm"
            disabled={pending}
            onClick={() => {
              update.mutate({ agent_id: null })
            }}
          >
            Disconnect
          </Button>
        </div>
      )}
      {error != null && (
        <p role="alert" className="text-destructive text-sm">
          {error.message}
        </p>
      )}
    </div>
  )
}

function AssistantHistory({
  orgID,
  projects,
  selectedID,
  update,
}: {
  orgID: string
  projects: VisibleProject[]
  selectedID?: string
  update: ReturnType<typeof useUpdateAgentPanel>
}) {
  const query = useOrgAgents(orgID, {
    filters: { omnara_assistants_only: true },
    sort: '-updated_at',
  })
  const agents = useInfiniteQueryItems(query)
  return (
    <section aria-label="Assistant history" className="space-y-2">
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
          disabled={update.isPending || agent.id === selectedID}
          className="hover:bg-muted flex w-full flex-col rounded-md border px-3 py-2 text-left disabled:opacity-60"
          onClick={() => {
            update.mutate({ agent_id: agent.id })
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
