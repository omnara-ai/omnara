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

/** Last activity as the API reports it: the latest event, or creation before any event. */
export function agentLastActiveAt(agent: Agent): string {
  return agent.activity?.last_activity_at ?? agent.created_at
}

/**
 * Microseconds since the epoch. Postgres keeps microseconds, so sorting on
 * `Date.parse` milliseconds alone could tie rows the API pages apart.
 */
export function timestampMicros(value: string): number {
  const match = /^(.*T\d{2}:\d{2}:\d{2})(?:\.(\d+))?(.*)$/.exec(value)
  const millis = Date.parse(match ? `${match[1]}${match[3]}` : value)
  if (Number.isNaN(millis)) return 0
  const fraction = (match?.[2] ?? '').padEnd(6, '0').slice(0, 6)
  return millis * 1000 + Number(fraction)
}

const publicIdAlphabet = 'abcdefghijklmnopqrstuvwxyz234567'

/**
 * Compares public IDs in the order of the UUIDs they encode, which is how the
 * API breaks sort ties. The base32 alphabet puts digits after letters, so plain
 * string comparison would disagree with it.
 */
export function comparePublicIds(left: string, right: string): number {
  const leftBody = left.slice(left.indexOf('_') + 1)
  const rightBody = right.slice(right.indexOf('_') + 1)
  const length = Math.min(leftBody.length, rightBody.length)
  for (let index = 0; index < length; index += 1) {
    const diff =
      publicIdAlphabet.indexOf(leftBody.charAt(index)) -
      publicIdAlphabet.indexOf(rightBody.charAt(index))
    if (diff !== 0) return diff
  }
  return leftBody.length - rightBody.length
}

/**
 * Order sibling subagents by most recently active first, matching the API's
 * `-last_activity_at` sort (activity, then ID) so merged pages keep the order
 * they were paged in.
 */
export function compareSubagentsByMostRecent(left: Agent, right: Agent): number {
  const activeDiff =
    timestampMicros(agentLastActiveAt(right)) - timestampMicros(agentLastActiveAt(left))
  if (activeDiff !== 0) return activeDiff
  return comparePublicIds(right.id, left.id)
}

/** The API counts direct subagents up to this cap; a count at the cap means at least that many. */
export const maxReportedSubagentCount = 100

export function formatSubagentCount(count: number): string {
  return count >= maxReportedSubagentCount ? `${maxReportedSubagentCount}+` : String(count)
}

/**
 * Whether a non-root row might have subagents worth listing. A row on the path to the
 * viewed agent always does; otherwise its parent's page reports a count, and a row
 * known only from the lineage waits for that page before guessing.
 */
export function subagentRowMayHaveChildren(
  reportedCount: number | undefined,
  hasLineageChild: boolean,
  parentListPending: boolean,
): boolean {
  if (hasLineageChild) return true
  return reportedCount === undefined ? !parentListPending : reportedCount > 0
}

/** Badge for a collapsed row: the reported count, else what its loaded list shows. */
export function collapsedSubagentCount(
  reportedCount: number | undefined,
  loadedCount: number | undefined,
  hasNextPage: boolean,
): string | undefined {
  if (reportedCount !== undefined) return formatSubagentCount(reportedCount)
  if (loadedCount === undefined) return undefined
  return `${loadedCount}${hasNextPage ? '+' : ''}`
}

/**
 * Deduplicate and order a parent's fetched subagents by most recently active.
 * Ensures the live `currentAgent` prop wins for its own row (keeping the list's
 * subagent count, which single-agent reads omit) and that a known lineage child
 * on the path to `currentAgent` remains visible even before later pages load.
 */
export function mergeSubagentChildren(
  fetched: readonly Agent[],
  lineageChild: Agent | undefined,
  currentAgent: Agent,
): Agent[] {
  const byId = new Map<string, Agent>()
  for (const child of fetched) {
    byId.set(
      child.id,
      child.id === currentAgent.id
        ? { ...currentAgent, subagent_count: currentAgent.subagent_count ?? child.subagent_count }
        : child,
    )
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
