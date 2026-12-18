import type { Agent, AgentSubagentTreeNode, GetAgentSubagentsResponse } from '@omnara/sdk'

import { agentStatusLabel, hasBackgroundWork } from '@/lib/agent-status'

export interface SubagentStatusAppearance {
  /** Full status label (used for tooltips and accessible descriptions). */
  label: string
  /** Compact status label shown on the right when the agent is not idle. */
  compactLabel: string | undefined
  dotClass: string
  textClass: string
  archived: boolean
}

export interface BuiltSubagentTree {
  rootNode: AgentSubagentTreeNode
  childrenByParent: ReadonlyMap<string, readonly AgentSubagentTreeNode[]>
  ancestorIds: ReadonlySet<string>
  hasSubagents: boolean
}

/** Last activity as the API reports it: the latest event, or creation before any event. */
export function agentLastActiveAt(node: Pick<AgentSubagentTreeNode, 'activity' | 'created_at'>) {
  return node.activity.last_activity_at || node.created_at
}

/**
 * Organizes the flat server-ordered response into a parent -> children map while
 * preserving the server's most-recently-active order and overlaying live fields
 * from the currently viewed agent.
 */
export function buildSubagentTree(
  response: GetAgentSubagentsResponse,
  currentAgent: Agent,
): BuiltSubagentTree | undefined {
  const byId = new Map<string, AgentSubagentTreeNode>()
  for (const node of response.agents) {
    if (node.id === currentAgent.id) {
      byId.set(node.id, {
        ...node,
        name: currentAgent.name,
        state: currentAgent.state,
        activity: currentAgent.activity ?? node.activity,
        updated_at: currentAgent.updated_at,
        archived_at: currentAgent.archived_at ?? node.archived_at,
      })
    } else {
      byId.set(node.id, node)
    }
  }

  const rootNode = byId.get(response.root_agent_id)
  if (!rootNode) return undefined

  const childrenByParent = new Map<string, AgentSubagentTreeNode[]>()
  for (const rawNode of response.agents) {
    const node = byId.get(rawNode.id) ?? rawNode
    const parentId = node.parent_agent_id
    if (parentId === undefined || !byId.has(parentId)) continue
    const siblings = childrenByParent.get(parentId)
    if (siblings) {
      siblings.push(node)
    } else {
      childrenByParent.set(parentId, [node])
    }
  }

  const ancestorIds = new Set<string>()
  let cursor = byId.get(currentAgent.id)?.parent_agent_id ?? currentAgent.parent_agent_id
  while (cursor !== undefined && !ancestorIds.has(cursor)) {
    ancestorIds.add(cursor)
    cursor = byId.get(cursor)?.parent_agent_id
  }

  const hasSubagents =
    (childrenByParent.get(rootNode.id)?.length ?? 0) > 0 || response.total_count > 1

  return { rootNode, childrenByParent, ancestorIds, hasSubagents }
}

export function subagentTreeLabel(node: Pick<AgentSubagentTreeNode, 'name' | 'subagent_key'>) {
  return node.name || (node.subagent_key ?? 'Agent')
}

export function isSubagentNodeExpandedByDefault(
  nodeId: string,
  rootId: string,
  ancestorIds: ReadonlySet<string>,
  currentAgentId: string,
): boolean {
  return nodeId === rootId || ancestorIds.has(nodeId) || nodeId === currentAgentId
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
