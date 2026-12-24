import { useVisibleProjectsList } from '@omnara/react'
import type { CurrentUserOrg } from '@omnara/sdk'
import { use, useState } from 'react'

import { Field, FieldLabel } from '@/components/ui/field'
import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'

import { AssistantSetupExpanded } from './assistant-launch-context'
import { AssistantCreateForm } from './AssistantCreateForm'
import { AssistantStatus } from './AssistantIntro'
import { ProjectPicker, useAssistantChoice } from './pickers'
import type { useAssistantSetup } from './useAssistantSetup'

export function AgentPanelSetup({
  org,
  provisioning,
  actions,
  preferredProjectID,
}: {
  org: CurrentUserOrg
  provisioning: boolean
  actions: ReturnType<typeof useAssistantSetup>
  preferredProjectID?: string
}) {
  const { create, attempt } = actions
  const [draft, setDraft] = useState<{ projectID: string; modelID?: string }>()
  const projectsQuery = useVisibleProjectsList(org.id, { enabled: use(AssistantSetupExpanded) })
  const projects = useInfiniteQueryItems(projectsQuery)
  const choice = useAssistantChoice(projects, projectsQuery, {
    itemID: (project) => project.id,
    eligible: (project) => project.access.can_operate,
    id: attempt?.project_id ?? draft?.projectID ?? preferredProjectID,
    onChange: (projectID) => {
      setDraft({ projectID })
      create.reset()
    },
  })
  const project = choice.value
  const projectField = (
    <Field className="min-w-0">
      <FieldLabel htmlFor="panel-project">Project</FieldLabel>
      <ProjectPicker
        id="panel-project"
        items={choice.options}
        query={projectsQuery}
        value={project}
        clearable={false}
        disabled={create.isPending}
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
        modelID={attempt?.model_id ?? draft?.modelID}
        onAddModel={() => {
          setDraft({ projectID: project.id })
        }}
        onModelChange={(modelID) => {
          setDraft({ projectID: project.id, modelID })
          create.reset()
        }}
        actions={actions}
        quiet={provisioning}
      />
    )
  }
  return (
    <>
      {provisioning && <AssistantStatus>Setting up your default assistant…</AssistantStatus>}
      {creationFields()}
    </>
  )
}
