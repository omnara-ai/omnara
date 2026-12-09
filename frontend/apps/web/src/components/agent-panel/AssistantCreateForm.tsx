import { useProjectModelGrants } from '@omnara/react'
import type { CurrentUserOrg, VisibleProject } from '@omnara/sdk'
import { use } from 'react'

import { ProjectModelCreateForm } from '@/components/projects/CreateModelButton'
import { useProjectModelCreation } from '@/components/projects/useProjectModelCreation'
import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'
import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'
import { canManageOrg } from '@/lib/permissions'

import { AssistantSetupExpanded } from './assistant-launch-context'
import { AssistantStatus } from './AssistantIntro'
import { ModelPicker, useAssistantChoice } from './pickers'
import type { useAssistantSetup } from './useAssistantSetup'

export function AssistantCreateForm({
  org,
  project,
  actions,
  quiet,
}: {
  org: CurrentUserOrg
  project: VisibleProject
  actions: ReturnType<typeof useAssistantSetup>
  quiet?: boolean
}) {
  const { create, attempt, pending, createAssistant } = actions
  const query = useProjectModelGrants(org.id, project.id, { sort: 'created_at', pageSize: 100 })
  const choice = useAssistantChoice(useInfiniteQueryItems(query), query, {
    itemID: (item) => item.model.id,
    eligible: (item) => item.grant.project_id === project.id && item.supports_tools,
    attemptID: attempt?.model_id,
    onChange: create.reset,
  })
  const model = choice.value
  const canAdd = canManageOrg(org.role) && project.access.can_manage_access
  const creation = useProjectModelCreation(org.id, {
    enabled: canAdd && choice.empty,
    preloadOnly: !use(AssistantSetupExpanded),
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
  if (choice.loading) return quiet ? null : <AssistantStatus>Loading…</AssistantStatus>
  if (!choice.empty)
    return (
      <>
        {choice.showPicker && (
          <div className="space-y-2">
            <Label htmlFor="panel-model">Model</Label>
            <ModelPicker
              id="panel-model"
              items={choice.options}
              query={query}
              value={model}
              clearable={false}
              disabled={pending}
              onValueChange={choice.onValueChange}
            />
          </div>
        )}
        <Button
          disabled={pending || model == null}
          loading={create.isPending}
          onClick={() => {
            if (model != null) createAssistant(project.id, model.model.id)
          }}
        >
          Create assistant
        </Button>
      </>
    )
  if (!canAdd)
    return (
      <p className="text-muted-foreground text-sm">
        Ask an admin to share a model that supports tools with this project.
      </p>
    )
  if (creation.error)
    return (
      <>
        <p role="alert">Could not load model providers.</p>
        <Button variant="outline" onClick={() => void creation.retry()}>
          Try again
        </Button>
      </>
    )
  return (
    <>
      <p className="text-muted-foreground text-sm">
        Choose a model with tool support for {project.name}.
      </p>
      <Button disabled={pending || !creation.canStart} onClick={creation.start}>
        Add a model
      </Button>
    </>
  )
}
