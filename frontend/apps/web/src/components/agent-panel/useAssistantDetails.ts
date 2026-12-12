import { useAgentQuery, type useCurrentOrgMembership, useOmnaraClient } from '@omnara/react'
import type { GetAgentResponse, MemberAssistant, VisibleProject } from '@omnara/sdk'
import { getProjectOptions } from '@omnara/sdk/tanstack'
import { useQuery } from '@tanstack/react-query'
import { useEffect } from 'react'

import { useReadableAssistantData } from './useReadableAssistantData'

export type AssistantAccess = 'operate' | 'read-only' | 'archived' | undefined

function assistantAccess(agent?: GetAgentResponse, project?: VisibleProject): AssistantAccess {
  if (agent?.agent.state === 'archived') return 'archived'
  if (agent?.managed === false || project?.access.can_operate === false) return 'read-only'
  return agent?.managed && project?.access.can_operate ? 'operate' : undefined
}

export function useAssistantDetails(
  orgID: string,
  assistant: MemberAssistant | null,
  refreshMembership: ReturnType<typeof useCurrentOrgMembership>['refetch'],
) {
  const client = useOmnaraClient()
  const projectID = assistant?.project_id ?? ''
  const agentID = assistant?.agent_id
  const agentQuery = useAgentQuery(orgID, projectID, agentID)
  const projectQuery = useQuery({
    ...getProjectOptions({ client, path: { orgID, projectID } }),
    enabled: assistant != null,
  })
  const agent = useReadableAssistantData(agentQuery)
  const project = useReadableAssistantData(projectQuery)
  const lost = agent.accessLost || project.accessLost
  useEffect(() => {
    if (lost) void refreshMembership({ cancelRefetch: false })
  }, [lost, agentID, refreshMembership])
  const failed = agentQuery.isError || projectQuery.isError
  return {
    agent: agent.data,
    project: project.data,
    access: assistantAccess(agent.data, project.data),
    isPending: !failed && (agentQuery.isPending || projectQuery.isPending),
    failed,
    retry: () => {
      void refreshMembership({ cancelRefetch: false })
      if (assistant == null) return
      void agentQuery.refetch({ cancelRefetch: false })
      void projectQuery.refetch({ cancelRefetch: false })
    },
  }
}
