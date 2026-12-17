import type { Agent } from '@omnara/sdk'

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

export function agentLastActiveAt(agent: Agent): string {
  return agent.activity?.last_activity_at ?? agent.updated_at
}

export function agentLastActiveMs(agent: Agent): number {
  const timestamp = Date.parse(agentLastActiveAt(agent))
  return Number.isNaN(timestamp) ? 0 : timestamp
}

/** Order sibling subagents by most recently active first, with deterministic fallbacks. */
export function compareSubagentsByMostRecent(left: Agent, right: Agent): number {
  const activeDiff = agentLastActiveMs(right) - agentLastActiveMs(left)
  if (activeDiff !== 0) return activeDiff
  const updatedDiff = Date.parse(right.updated_at) - Date.parse(left.updated_at)
  if (!Number.isNaN(updatedDiff) && updatedDiff !== 0) return updatedDiff
  const createdDiff = Date.parse(right.created_at) - Date.parse(left.created_at)
  if (!Number.isNaN(createdDiff) && createdDiff !== 0) return createdDiff
  return right.id.localeCompare(left.id)
}

/**
 * Deduplicate and order a parent's fetched subagents by most recently active.
 * Ensures the live `currentAgent` prop wins for its own row and that a known lineage
 * child on the path to `currentAgent` remains visible even before later pages load.
 */
export function mergeSubagentChildren(
  fetched: readonly Agent[],
  lineageChild: Agent | undefined,
  currentAgent: Agent,
): Agent[] {
  const byId = new Map<string, Agent>()
  for (const child of fetched) {
    byId.set(child.id, child.id === currentAgent.id ? currentAgent : child)
  }
  if (lineageChild !== undefined && !byId.has(lineageChild.id)) {
    byId.set(lineageChild.id, lineageChild.id === currentAgent.id ? currentAgent : lineageChild)
  }
  return [...byId.values()].sort(compareSubagentsByMostRecent)
}

export function subagentTreeLabel(agent: Agent): string {
  return agent.name || (agent.subagent_key ?? 'Agent')
}

export function isSubagentNodeExpandedByDefault(
  nodeId: string,
  rootId: string,
  ancestorIds: ReadonlySet<string>,
  currentAgentId: string,
): boolean {
  return nodeId === rootId || ancestorIds.has(nodeId) || nodeId === currentAgentId
}

export function subagentStatusAppearance(agent: Agent): SubagentStatusAppearance {
  const activity = agent.activity
  const label = agentStatusLabel(agent) ?? (agent.state === 'archived' ? 'Archived' : 'Idle')
  if (activity?.state === 'running') {
    return {
      label,
      compactLabel: 'Working',
      dotClass: 'bg-success',
      textClass: 'text-success',
      archived: false,
    }
  }
  if (activity?.state === 'waiting_on_interaction') {
    return {
      label,
      compactLabel: 'Waiting',
      dotClass: 'bg-warning',
      textClass: 'text-warning',
      archived: false,
    }
  }
  if (activity?.state === 'idle' && hasBackgroundWork(activity)) {
    return {
      label,
      compactLabel: 'Working',
      dotClass: 'bg-success/75',
      textClass: 'text-muted-foreground',
      archived: false,
    }
  }
  if (activity?.state === 'archived' || agent.state === 'archived') {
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
