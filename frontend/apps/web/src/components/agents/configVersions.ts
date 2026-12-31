import type { AgentConfigSummary } from '@omnara/sdk'

import type { VersionSource } from '@/components/agents/agentConfigVersionDiff'

/** One saved config in an agent's or profile's history. */
export interface ConfigVersionEntry {
  number: number
  reason: string
  current: boolean
  createdAt: string
  config: AgentConfigSummary
}

/** The unsaved working config in the editor that versions can be merged into. */
export interface ConfigVersionDraft {
  source: VersionSource
  /** Whether the draft differs from the saved current config. */
  dirty: boolean
  onChange: (source: string) => void
  /** Closes the history so the user can review and save the draft. */
  onReview: () => void
}

export interface ConfigVersionRestore {
  pending: boolean
  /** Resolves to an error message, or null once the version is current again. */
  onRestore: (entry: ConfigVersionEntry, source: VersionSource) => Promise<string | null>
}

export interface ConfigVersionHistoryProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  orgId: string
  projectId: string
  /** Name of the profile or agent the history belongs to. */
  subject: string
  entries: ConfigVersionEntry[]
  status: 'pending' | 'error' | 'success'
  onRetry: () => void
  hasMore: boolean
  loadingMore: boolean
  onLoadMore: () => void
  reasonLabel: (reason: string) => string
  draft?: ConfigVersionDraft
  restore?: ConfigVersionRestore
}

/** Compare-select key for the editor's unsaved draft. */
export const draftCompareKey = 'draft'

export function defaultCompareKey(entries: ConfigVersionEntry[], selected: ConfigVersionEntry) {
  if (!selected.current) {
    const current = entries.find((entry) => entry.current)
    if (current) return String(current.number)
  }
  const older = entries.find((entry) => entry.number < selected.number)
  return older ? String(older.number) : null
}

/** The nearest older version that saved exactly the same config, if any. */
export function sameConfigAs(entries: ConfigVersionEntry[], entry: ConfigVersionEntry) {
  return entries.find((other) => other.number < entry.number && other.config.id === entry.config.id)
    ?.number
}

const profileReasonLabels = new Map([
  ['create', 'Created'],
  ['retarget', 'Updated'],
  ['restore', 'Restored'],
])

export function profileVersionReasonLabel(reason: string) {
  return profileReasonLabels.get(reason) ?? 'Saved'
}

const agentReasonLabels = new Map([
  ['launch', 'Launched'],
  ['api', 'Updated'],
  ['assistant_update', 'Assistant update'],
  ['machine_deleted', 'Machine removed'],
])

export function agentConfigVersionReasonLabel(reason: string) {
  return agentReasonLabels.get(reason) ?? 'Changed'
}
