import type { Agent, AgentSubagentTreeNode, GetAgentSubagentsResponse } from '@omnara/sdk'

import { agentStatusLabel, hasBackgroundWork } from '@/lib/agent-status'

export interface SubagentStatusAppearance {
  label: string
  compactLabel: string | undefined
  dotClass: string
  textClass: string
  archived: boolean
}

export interface BuiltSubagentTree {
  rootNode: AgentSubagentTreeNode
  childrenByParent: ReadonlyMap<string, readonly AgentSubagentTreeNode[]>
  nextCursorByParent: ReadonlyMap<string, string | null>
  pathChildByParent: ReadonlyMap<string, AgentSubagentTreeNode>
  ancestorIds: ReadonlySet<string>
  currentNode: AgentSubagentTreeNode | undefined
}

export function agentLastActiveAt(node: Pick<AgentSubagentTreeNode, 'activity' | 'created_at'>) {
  return node.activity.last_activity_at || node.created_at
}

export function buildSubagentTree(
  response: GetAgentSubagentsResponse,
  currentAgent: Agent,
): BuiltSubagentTree | undefined {
  const byId = new Map<string, AgentSubagentTreeNode>()
  for (const node of response.agents) {
    byId.set(
      node.id,
      node.id === currentAgent.id
        ? {
            ...node,
            name: currentAgent.name,
            state: currentAgent.state,
            activity: currentAgent.activity ?? node.activity,
            updated_at: currentAgent.updated_at,
            archived_at: currentAgent.archived_at ?? node.archived_at,
          }
        : node,
    )
  }
  const rootNode = byId.get(response.root_agent_id)
  if (!rootNode) return undefined

  const childrenByParent = new Map<string, AgentSubagentTreeNode[]>()
  for (const node of byId.values()) {
    if (node.parent_agent_id === undefined || !byId.has(node.parent_agent_id)) continue
    const siblings = childrenByParent.get(node.parent_agent_id)
    if (siblings) siblings.push(node)
    else childrenByParent.set(node.parent_agent_id, [node])
  }

  const currentNode = byId.get(currentAgent.id)
  const ancestorIds = new Set<string>()
  const pathChildByParent = new Map<string, AgentSubagentTreeNode>()
  let child = currentNode
  while (child?.parent_agent_id !== undefined && !ancestorIds.has(child.parent_agent_id)) {
    ancestorIds.add(child.parent_agent_id)
    pathChildByParent.set(child.parent_agent_id, child)
    child = byId.get(child.parent_agent_id)
  }

  const nextCursorByParent = new Map(
    response.branches.map((branch) => [branch.parent_agent_id, branch.next_cursor]),
  )
  return {
    rootNode,
    childrenByParent,
    nextCursorByParent,
    pathChildByParent,
    ancestorIds,
    currentNode,
  }
}

export function withPathChild(
  loaded: readonly AgentSubagentTreeNode[],
  pathChild: AgentSubagentTreeNode | undefined,
  currentNode: AgentSubagentTreeNode | undefined,
): AgentSubagentTreeNode[] {
  const seen = new Set<string>()
  const children: AgentSubagentTreeNode[] = []
  for (const node of loaded) {
    if (seen.has(node.id)) continue
    seen.add(node.id)
    children.push(currentNode !== undefined && node.id === currentNode.id ? currentNode : node)
  }
  if (pathChild && !seen.has(pathChild.id)) children.push(pathChild)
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
