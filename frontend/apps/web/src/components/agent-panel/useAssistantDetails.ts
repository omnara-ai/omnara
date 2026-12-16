import { useAgentQuery, type useCurrentOrgMembership, useOmnaraClient } from '@omnara/react'
import type { GetAgentResponse, MemberAssistant, VisibleProject } from '@omnara/sdk'
import { getAgentQueryKey, getProjectOptions } from '@omnara/sdk/tanstack'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useEffect } from 'react'

import { useReadableAssistantData } from './useReadableAssistantData'

export type AssistantAccess = 'operate' | 'read-only' | 'archived' | 'unavailable' | undefined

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
  const queryClient = useQueryClient()
  const projectID = assistant?.project_id ?? ''
  const agentID = assistant?.agent_id
  const agentQuery = useAgentQuery(orgID, projectID, agentID)
  const projectOptions = getProjectOptions({ client, path: { orgID, projectID } })
  const projectQuery = useQuery({ ...projectOptions, enabled: assistant != null })
  const agent = useReadableAssistantData(agentQuery)
  const project = useReadableAssistantData(projectQuery)
  const unavailable =
    agent.accessLost || project.accessLost || agent.data?.agent.state === 'archived'
  useEffect(() => {
    if (unavailable) void refreshMembership()
  }, [unavailable, agentID, refreshMembership])
  const failed = agentQuery.isError || projectQuery.isError
  const access: AssistantAccess =
    assistantAccess(agent.data, project.data) ?? (failed ? 'unavailable' : undefined)
  return {
    agent: agent.data,
    project: project.data,
    access,
    isPending: !failed && (agentQuery.isPending || projectQuery.isPending),
    failed,
    revalidate: () => {
      if (agentID == null) return
      if (unavailable) void refreshMembership({ cancelRefetch: false })
      const agentKey = getAgentQueryKey({ client, path: { orgID, projectID, agentID } })
      for (const queryKey of [agentKey, projectOptions.queryKey]) {
        void queryClient.refetchQueries(
          { queryKey, exact: true, stale: true },
          { cancelRefetch: false },
        )
      }
    },
    retry: () => {
      void refreshMembership({ cancelRefetch: false })
      if (assistant == null) return
      void agentQuery.refetch({ cancelRefetch: false })
      void projectQuery.refetch({ cancelRefetch: false })
    },
  }
}
