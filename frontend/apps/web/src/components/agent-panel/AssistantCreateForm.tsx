import { useProjectModelGrants } from '@omnara/react'
import type { CurrentUserOrg, VisibleProject } from '@omnara/sdk'
import { type ReactNode, use } from 'react'

import { ProjectModelCreateForm } from '@/components/projects/CreateModelButton'
import { useProjectModelCreation } from '@/components/projects/useProjectModelCreation'
import { Button } from '@/components/ui/button'
import { Field, FieldLabel } from '@/components/ui/field'
import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'
import { canManageOrg } from '@/lib/permissions'

import { AssistantSetupExpanded } from './assistant-launch-context'
import { AssistantStatus } from './AssistantIntro'
import { ModelPicker, useAssistantChoice } from './pickers'
import type { useAssistantSetup } from './useAssistantSetup'

export function AssistantCreateForm({
  org,
  project,
  projectField,
  modelID,
  onAddModel,
  onModelChange,
  actions,
  quiet,
}: {
  org: CurrentUserOrg
  project: VisibleProject
  projectField: ReactNode
  modelID?: string
  onAddModel: () => void
  onModelChange: (id: string) => void
  actions: ReturnType<typeof useAssistantSetup>
  quiet?: boolean
}) {
  const { create, update, pending, createAssistant } = actions
  const expanded = use(AssistantSetupExpanded)
  const query = useProjectModelGrants(org.id, project.id, {
    sort: 'created_at',
    pageSize: 100,
    preloadOnly: !expanded,
  })
  const choice = useAssistantChoice(useInfiniteQueryItems(query), query, {
    itemID: (item) => item.model.id,
    eligible: (item) => item.grant.project_id === project.id && item.supports_tools,
    id: modelID,
    onChange: onModelChange,
  })
  const model = choice.value
  const canAdd = canManageOrg(org.role) && project.access.can_manage_access
  const creation = useProjectModelCreation(org.id, {
    enabled: canAdd && choice.empty,
    preloadOnly: !expanded,
  })
  if (canAdd && creation.open)
    return (
      <ProjectModelCreateForm
        orgId={org.id}
        projectId={project.id}
        providers={creation.providers}
        onDone={creation.close}
      />
    )

  function modelField() {
    if (choice.loading) return quiet ? null : <AssistantStatus>Loading…</AssistantStatus>
    if (!choice.empty)
      return (
        <Field className="min-w-0">
          <FieldLabel htmlFor="panel-model">Model</FieldLabel>
          <ModelPicker
            id="panel-model"
            items={choice.options}
            query={query}
            value={model}
            clearable={false}
            disabled={pending}
            onValueChange={choice.onValueChange}
          />
        </Field>
      )
    if (!canAdd)
      return (
        <p className="text-muted-foreground min-h-10 content-center text-sm">
          Ask an admin to share a model your assistant can use.
        </p>
      )
    if (creation.error)
      return (
        <div role="alert" className="space-y-2 text-center text-sm">
          <p>Could not load model providers.</p>
          <Button variant="outline" onClick={() => void creation.retry()}>
            Try again
          </Button>
        </div>
      )
    return (
      <Button
        disabled={pending || !creation.canStart}
        onClick={() => {
          onAddModel()
          creation.start()
        }}
      >
        Add a model
      </Button>
    )
  }

  return (
    <>
      <div className="@container">
        <div className="grid items-end gap-4 @md:grid-cols-2">
          {projectField}
          {modelField()}
        </div>
      </div>
      {model != null && (
        <Button
          disabled={pending}
          loading={create.isPending}
          onClick={() => {
            createAssistant(project.id, model.model.id)
          }}
        >
          Create assistant
        </Button>
      )}
      {model != null && update.isIdle && create.error != null && (
        <p role="alert" className="text-destructive text-sm">
          {create.error.message}
        </p>
      )}
    </>
  )
}
