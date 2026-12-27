import { isAgentActive, useAgentQuery } from '@omnara/react'
import type { Agent } from '@omnara/sdk'
import { Link } from '@tanstack/react-router'

import { AgentIcon } from '@/components/agents/AgentIcon'
import { agentIcon, profileIcon } from '@/lib/agent-icon'
import { type AgentViewMode, agentViewPaths } from '@/lib/agent-view-mode'
import { registerViewOnlyControl } from '@/lib/dashboard-page'
import { cn } from '@/lib/utils'

const referenceLinkClass = 'flex min-w-0 items-center gap-1.5 hover:underline'
const referenceIconClass = 'size-4 rounded-[2px]'

export function ProfileReferenceLink({
  projectId,
  profileId,
  name,
  className,
}: {
  projectId: string
  profileId: string
  name: string
  className?: string
}) {
  return (
    <Link
      ref={registerViewOnlyControl}
      to="/projects/$projectId/agent-profiles/$profileId/configuration"
      params={{ projectId, profileId }}
      className={cn(referenceLinkClass, className)}
    >
      <AgentIcon icon={profileIcon(profileId)} className={referenceIconClass} />
      <span className="truncate">{name}</span>
    </Link>
  )
}

export type AgentReference = Pick<Agent, 'id' | 'project_id' | 'agent_profile_id' | 'activity'>

export function AgentReferenceLink({
  agent,
  name,
  view,
}: {
  agent: AgentReference
  name: string
  view: AgentViewMode
}) {
  return (
    <Link
      ref={registerViewOnlyControl}
      to={agentViewPaths[view]}
      params={{ projectId: agent.project_id, agentId: agent.id }}
      className={referenceLinkClass}
    >
      <AgentIcon
        icon={agentIcon(agent.agent_profile_id, agent.id)}
        animated={isAgentActive(agent)}
        className={referenceIconClass}
      />
      <span className="truncate">{name}</span>
    </Link>
  )
}

export function FetchedAgentReferenceLink({
  orgId,
  projectId,
  agentId,
  view,
}: {
  orgId: string
  projectId: string
  agentId: string
  view: AgentViewMode
}) {
  const { data } = useAgentQuery(orgId, projectId, agentId)
  if (!data) {
    return (
      <Link
        ref={registerViewOnlyControl}
        to={agentViewPaths[view]}
        params={{ projectId, agentId }}
        className="truncate font-mono text-xs hover:underline"
      >
        {agentId}
      </Link>
    )
  }
  return <AgentReferenceLink agent={data.agent} name={data.agent.name || 'Agent'} view={view} />
}
