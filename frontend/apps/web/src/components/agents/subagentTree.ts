import type { Agent, AgentSubagentTreeNode } from '@omnara/sdk'

import { agentStatusLabel, hasBackgroundWork } from '@/lib/agent-status'

export interface SubagentStatusAppearance {
  label: string
  compactLabel: string | undefined
  dotClass: string
  textClass: string
  archived: boolean
}

export function agentLastActiveAt(node: Pick<AgentSubagentTreeNode, 'activity' | 'created_at'>) {
  return node.activity.last_activity_at || node.created_at
}

export function agentAsTreeNode(agent: Agent, hasSubagents = false): AgentSubagentTreeNode {
  const node: AgentSubagentTreeNode = {
    id: agent.id,
    project_id: agent.project_id,
    name: agent.name,
    state: agent.state,
    has_subagents: hasSubagents || (agent.activity?.working_subagents.count ?? 0) > 0,
    activity: agent.activity ?? {
      state: agent.state === 'archived' ? 'archived' : 'idle',
      last_activity_at: agent.updated_at,
      open_interactions: { question_count: 0, permission_request_count: 0 },
      running_processes: { count: 0, process_ids: [] },
      working_subagents: { count: 0, agent_ids: [] },
    },
    created_at: agent.created_at,
    updated_at: agent.updated_at,
  }
  if (agent.agent_profile_id !== undefined) node.agent_profile_id = agent.agent_profile_id
  if (agent.parent_agent_id !== undefined) node.parent_agent_id = agent.parent_agent_id
  if (agent.subagent_key !== undefined) node.subagent_key = agent.subagent_key
  if (agent.archived_at !== undefined) node.archived_at = agent.archived_at
  return node
}

export function withPathChild(
  loaded: readonly AgentSubagentTreeNode[],
  pathChild: AgentSubagentTreeNode | undefined,
  currentNode: AgentSubagentTreeNode,
): AgentSubagentTreeNode[] {
  const seen = new Set<string>()
  const children: AgentSubagentTreeNode[] = []
  for (const node of loaded) {
    if (seen.has(node.id)) continue
    seen.add(node.id)
    children.push(
      node.id === currentNode.id
        ? { ...currentNode, has_subagents: node.has_subagents || currentNode.has_subagents }
        : node,
    )
  }
  if (pathChild && !seen.has(pathChild.id)) {
    children.push(pathChild)
  }
  return children
}

export function subagentTreeLabel(node: Pick<AgentSubagentTreeNode, 'name' | 'subagent_key'>) {
  return node.name || (node.subagent_key ?? 'Agent')
}

export function subagentStatusAppearance(
  node: Pick<AgentSubagentTreeNode, 'state' | 'activity'>,
): SubagentStatusAppearance {
  const activity = node.activity
  const label = agentStatusLabel(node) ?? (node.state === 'archived' ? 'Archived' : 'Idle')
  if (activity.state === 'running') {
    return {
      label,
      compactLabel: 'Working',
      dotClass: 'bg-success',
      textClass: 'text-success',
      archived: false,
    }
  }
  if (activity.state === 'waiting_on_interaction') {
    return {
      label,
      compactLabel: 'Waiting',
      dotClass: 'bg-warning',
      textClass: 'text-warning',
      archived: false,
    }
  }
  if (activity.state === 'idle' && hasBackgroundWork(activity)) {
    return {
      label,
      compactLabel: 'Working',
      dotClass: 'bg-success/75',
      textClass: 'text-muted-foreground',
      archived: false,
    }
  }
  if (activity.state === 'archived' || node.state === 'archived') {
    return {
      label: 'Archived',
      compactLabel: 'Archived',
      dotClass: 'bg-muted-foreground/25',
      textClass: 'text-muted-foreground/80',
      archived: true,
    }
  }
  return {
    label,
    compactLabel: undefined,
    dotClass: 'bg-muted-foreground/45',
    textClass: 'text-muted-foreground',
    archived: false,
  }
}
