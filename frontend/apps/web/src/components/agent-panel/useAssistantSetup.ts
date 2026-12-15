import { useCreateAssistantAgent } from '@omnara/react'
import type { CurrentOrgMembership } from '@omnara/sdk'
import { useEffect, useRef, useState } from 'react'

export function useAssistantSetup(orgID: string, membership: CurrentOrgMembership | undefined) {
  const create = useCreateAssistantAgent(orgID)
  const submitting = useRef(false)
  const [fromWelcome, setFromWelcome] = useState(false)
  const attempt = create.isSuccess ? undefined : create.variables
  const { isPending, isSuccess, reset } = create
  const assistant = membership?.assistant
  useEffect(() => {
    if (isSuccess || (create.isError && assistant != null)) reset()
  }, [isSuccess, create.isError, assistant, reset])

  function createAssistant(projectID: string, modelID: string) {
    if (isPending || submitting.current) return
    submitting.current = true
    setFromWelcome(membership?.welcome_pending === true)
    create.mutate(
      { project_id: projectID, model_id: modelID },
      {
        onSettled: () => {
          submitting.current = false
        },
      },
    )
  }

  return {
    create,
    attempt,
    createAssistant,
    creatingFromWelcome: isPending && fromWelcome,
    membership: isPending && assistant != null ? undefined : membership,
    created: isSuccess && create.data.agent_id === assistant?.agent_id,
  }
}
