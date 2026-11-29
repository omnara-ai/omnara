import {
  type useCreateAssistantAgent,
  useProjectModelGrants,
  useVisibleProjectsList,
} from '@omnara/react'
import type { AgentPanel, CurrentUserOrg, VisibleProject } from '@omnara/sdk'
import { useContext, useEffect, useRef, useState } from 'react'

import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'

import { AssistantContext } from './assistant-context'

function defaultProject(projects: VisibleProject[], preferredID: string | undefined) {
  return (
    projects.find((item) => item.id === preferredID) ??
    projects
      .slice()
      .sort((left, right) => Date.parse(left.created_at) - Date.parse(right.created_at))[0]
  )
}

function needsPicker(query: { isError: boolean; hasNextPage: boolean }, count: number): boolean {
  return query.isError || query.hasNextPage || count > 1
}

export function useAssistantCreation({
  org,
  panel,
  create,
  disabled = false,
  onChange,
  onCreated,
}: {
  org: CurrentUserOrg
  panel: AgentPanel
  create: ReturnType<typeof useCreateAssistantAgent>
  disabled?: boolean
  onChange?: () => void
  onCreated?: () => void
}) {
  const { bootstrap } = useContext(AssistantContext)
  const [projectID, setProjectID] = useState('')
  const [modelID, setModelID] = useState('')
  const requestID = useRef<string | null>(null)
  const projectsQuery = useVisibleProjectsList(org.id, {})
  const projects = useInfiniteQueryItems(projectsQuery).filter((item) => item.org_id === org.id)
  const project =
    projects.find((item) => item.id === projectID) ??
    defaultProject(projects, bootstrap?.scope.project_id)
  const modelsQuery = useProjectModelGrants(org.id, project?.id ?? '', {
    sort: 'created_at',
    pageSize: 100,
    enabled: project != null,
  })
  const models = useInfiniteQueryItems(modelsQuery).filter(
    (item) => item.grant.project_id === project?.id && item.supports_tools,
  )
  const model = models.find((item) => item.model.id === modelID) ?? models[0]
  const { hasNextPage, isFetchingNextPage, isError, fetchNextPage } = modelsQuery
  useEffect(() => {
    if (model == null && hasNextPage && !isFetchingNextPage && !isError) void fetchNextPage()
  }, [fetchNextPage, hasNextPage, isError, isFetchingNextPage, model])
  const queued = bootstrap?.scope.project_id === project?.id ? bootstrap : null
  const creatingAutomatically =
    queued != null && queued.error == null && (queued.model === 'available' || queued.pending)

  function resetRequest() {
    requestID.current = null
    create.reset()
    onChange?.()
  }

  function chooseProject(id: string) {
    setProjectID(id)
    setModelID('')
    resetRequest()
  }
  function chooseModel(id: string) {
    setModelID(id)
    resetRequest()
  }
  function submit() {
    if (project == null || model == null) return
    requestID.current ??= crypto.randomUUID()
    void create
      .mutateAsync({
        orgID: org.id,
        body: {
          project_id: project.id,
          request_id: requestID.current,
          expected_revision: panel.revision,
          automatic: false,
          model_id: model.model.id,
        },
      })
      .then(onCreated, () => undefined)
  }

  return {
    projectsQuery,
    projects,
    project,
    modelsQuery,
    models,
    model,
    pickProject: needsPicker(projectsQuery, projects.length),
    pickModel: needsPicker(modelsQuery, models.length),
    noModel: modelsQuery.isSuccess && !modelsQuery.hasNextPage && model == null,
    failed: projectsQuery.isError || modelsQuery.isError,
    provisioning: queued?.model === 'provisioning',
    creatingAutomatically,
    busy: disabled || create.isPending || creatingAutomatically,
    chooseProject,
    chooseModel,
    submit,
  }
}
