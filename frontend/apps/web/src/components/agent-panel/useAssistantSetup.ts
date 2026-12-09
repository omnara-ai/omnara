import { useCreateAssistantAgent, useUpdateCurrentOrgMembership } from '@omnara/react'
import type { CurrentOrgMembership } from '@omnara/sdk'
import { useCallback, useEffect, useRef } from 'react'

export function useAssistantSetup(orgID: string, membership: CurrentOrgMembership | undefined) {
  const create = useCreateAssistantAgent(orgID)
  const update = useUpdateCurrentOrgMembership(orgID)
  const submitting = useRef(false)
  const attempt = create.isSuccess ? undefined : create.variables
  const pending = create.isPending || update.isPending
  const { reset: resetCreate } = create
  const { reset: resetUpdate } = update
  const reset = useCallback(() => {
    resetCreate()
    resetUpdate()
  }, [resetCreate, resetUpdate])

  const selectedAgentID = membership && (membership.assistant?.agent_id ?? null)
  const previousSelection = useRef(selectedAgentID)
  useEffect(() => {
    if (pending || selectedAgentID === undefined || selectedAgentID === previousSelection.current)
      return
    previousSelection.current = selectedAgentID
    reset()
  }, [pending, selectedAgentID, reset])

  function releaseSubmit() {
    submitting.current = false
  }

  function createAssistant(projectID: string, modelID: string) {
    if (pending || submitting.current) return
    submitting.current = true
    resetUpdate()
    const retry = attempt?.project_id === projectID && attempt.model_id === modelID
    void create
      .mutateAsync({
        project_id: projectID,
        model_id: modelID,
        idempotencyKey: retry ? attempt.idempotencyKey : crypto.randomUUID(),
      })
      .then(releaseSubmit, releaseSubmit)
  }

  return { create, update, attempt, pending, reset, createAssistant }
}
