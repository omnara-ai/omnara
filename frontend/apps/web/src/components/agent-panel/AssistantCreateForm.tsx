import type { useCreateAssistantAgent } from '@omnara/react'
import type { CurrentUserOrg, VisibleProject } from '@omnara/sdk'
import { useRef, useState } from 'react'

import { ProjectModelCreateButton } from '@/components/projects/CreateModelButton'
import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'
import { canManageOrg } from '@/lib/permissions'

import { AssistantStatus } from './AssistantIntro'
import { ModelPicker } from './pickers'
import { useAssistantModels } from './useAssistantModels'

export function AssistantCreateForm({
  org,
  project,
  create,
  disabled,
  quiet,
  onBeforeCreate,
}: {
  org: CurrentUserOrg
  project: VisibleProject
  create: ReturnType<typeof useCreateAssistantAgent>
  disabled: boolean
  quiet?: boolean
  onBeforeCreate?: () => void
}) {
  const [modelID, setModelID] = useState('')
  const attempt = useRef<{ modelID: string; key: string } | null>(null)
  const { query, models } = useAssistantModels(org.id, project.id)
  const model = models.find((item) => item.model.id === modelID) ?? models[0] ?? null
  if (model == null && !query.isError) {
    if (query.isPending || query.hasNextPage)
      return quiet ? null : <AssistantStatus>Loading…</AssistantStatus>
    return canManageOrg(org.role) && project.access.can_manage_access ? (
      <ProjectModelCreateButton orgId={org.id} projectId={project.id}>
        Add a model
      </ProjectModelCreateButton>
    ) : (
      <p className="text-muted-foreground text-sm">
        Ask an admin to share a model that supports tools with this project.
      </p>
    )
  }
  return (
    <>
      {(query.isError || query.hasNextPage || models.length > 1) && (
        <div className="space-y-2">
          <Label htmlFor="panel-model">Model</Label>
          <ModelPicker
            id="panel-model"
            items={models}
            query={query}
            value={model}
            clearable={false}
            disabled={disabled}
            onValueChange={(item) => {
              attempt.current = null
              setModelID(item?.model.id ?? '')
              create.reset()
            }}
          />
        </div>
      )}
      <Button
        disabled={disabled || model == null}
        loading={create.isPending}
        onClick={() => {
          if (model == null) return
          if (attempt.current?.modelID !== model.model.id)
            attempt.current = { modelID: model.model.id, key: crypto.randomUUID() }
          onBeforeCreate?.()
          create.mutate(
            {
              project_id: project.id,
              model_id: model.model.id,
              idempotencyKey: attempt.current.key,
            },
            {
              onSuccess: () => {
                attempt.current = null
              },
            },
          )
        }}
      >
        Create assistant
      </Button>
    </>
  )
}
