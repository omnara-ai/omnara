import { type useCreateAssistantAgent, useProjectModelGrants } from '@omnara/react'
import type { CurrentUserOrg, VisibleProject } from '@omnara/sdk'
import { useEffect, useRef } from 'react'

import { ProjectModelCreateForm } from '@/components/projects/CreateModelButton'
import { useProjectModelCreation } from '@/components/projects/useProjectModelCreation'
import { Button } from '@/components/ui/button'
import { Label } from '@/components/ui/label'
import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'
import { canManageOrg } from '@/lib/permissions'

import { AssistantStatus } from './AssistantIntro'
import { ModelPicker, useAssistantChoice } from './pickers'

function useAssistantModels(orgID: string, projectID: string, selectedID?: string | null) {
  const query = useProjectModelGrants(orgID, projectID, { sort: 'created_at', pageSize: 100 })
  const models = useInfiniteQueryItems(query).filter(
    (item) => item.grant.project_id === projectID && item.supports_tools,
  )
  const needsPage =
    models.length === 0 ||
    (selectedID != null && !models.some((item) => item.model.id === selectedID))
  const { hasNextPage, isFetching, isError, fetchNextPage } = query
  useEffect(() => {
    if (needsPage && hasNextPage && !isFetching && !isError) void fetchNextPage()
  }, [needsPage, hasNextPage, isFetching, isError, fetchNextPage])
  return { query, models }
}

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
  const submitting = useRef(false)
  const attempt =
    create.variables?.project_id === project.id && !create.isSuccess ? create.variables : undefined
  const { query, models } = useAssistantModels(org.id, project.id, attempt?.model_id)
  const choice = useAssistantChoice(
    models,
    query,
    (item) => item.model.id,
    attempt?.model_id,
    create.reset,
  )
  const model = choice.value
  function releaseSubmit() {
    submitting.current = false
  }
  const canAdd = canManageOrg(org.role) && project.access.can_manage_access
  const empty = models.length === 0 && !query.isError
  const creation = useProjectModelCreation(
    org.id,
    canAdd && empty && !query.isPending && !query.hasNextPage,
  )
  if (canAdd && creation.open)
    return (
      <ProjectModelCreateForm
        orgId={org.id}
        projectId={project.id}
        providers={creation.providers}
        onDone={creation.close}
      />
    )
  if (empty) {
    if (query.isPending || query.hasNextPage)
      return quiet ? null : <AssistantStatus>Loading…</AssistantStatus>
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
        <Button disabled={disabled || !creation.canStart} onClick={creation.start}>
          Add a model
        </Button>
      </>
    )
  }
  return (
    <>
      {choice.showPicker && (
        <div className="space-y-2">
          <Label htmlFor="panel-model">Model</Label>
          <ModelPicker
            id="panel-model"
            items={models}
            query={query}
            value={model}
            clearable={false}
            disabled={disabled}
            onValueChange={choice.onValueChange}
          />
        </div>
      )}
      <Button
        disabled={disabled || model == null}
        loading={create.isPending}
        onClick={() => {
          if (model == null || submitting.current) return
          submitting.current = true
          onBeforeCreate?.()
          void create
            .mutateAsync({
              project_id: project.id,
              model_id: model.model.id,
              idempotencyKey:
                attempt?.model_id === model.model.id ? attempt.idempotencyKey : crypto.randomUUID(),
            })
            .then(releaseSubmit, releaseSubmit)
        }}
      >
        Create assistant
      </Button>
    </>
  )
}
