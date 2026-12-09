import { useCreateAssistantAgent, useUpdateCurrentOrgMembership } from '@omnara/react'
import type { CurrentOrgMembership } from '@omnara/sdk'
import { useCallback, useEffect, useRef } from 'react'

export function useAssistantSetup(orgID: string, membership: CurrentOrgMembership | undefined) {
  const create = useCreateAssistantAgent(orgID)
  const update = useUpdateCurrentOrgMembership(orgID)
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
  return { create, update, pending, reset }
}
