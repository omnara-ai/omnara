import { useAgentQuery, type useCurrentOrgMembership, useOmnaraClient } from '@omnara/react'
import type { MemberAssistant } from '@omnara/sdk'
import { getProjectOptions } from '@omnara/sdk/tanstack'
import { useQuery } from '@tanstack/react-query'
import { useEffect } from 'react'

import { useReadableAssistantData } from './useReadableAssistantData'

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
    hasOperateAccess:
      project.data?.access.can_operate === true &&
      agent.data?.managed === true &&
      agent.data.agent.state !== 'archived',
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
