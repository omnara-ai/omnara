import { useAgentConfigVersions, useUpdateAgentConfig } from '@omnara/react'
import { type Agent, ApiError } from '@omnara/sdk'
import { useState } from 'react'

import { VersionHistoryButton } from '@/components/agents/AgentProfileVersionHistory'
import { ConfigVersionHistory } from '@/components/agents/ConfigVersionHistory'
import {
  agentConfigVersionReasonLabel,
  type ConfigVersionDraft,
  type ConfigVersionEntry,
} from '@/components/agents/configVersions'

/**
 * The agent's config version, which opens the history of configs it has run
 * with. Restoring a version replaces the agent's config like saving does.
 */
export function AgentConfigVersionHistory({
  orgId,
  projectId,
  agent,
  expectedCurrentConfigId,
  canManage,
  draft,
  onRestored,
}: {
  orgId: string
  projectId: string
  agent: Agent
  /** Config the editor was opened with; restoring conflicts if the agent moved on. */
  expectedCurrentConfigId: string
  canManage: boolean
  draft?: Omit<ConfigVersionDraft, 'onReview'>
  onRestored: () => void
}) {
  const [open, setOpen] = useState(false)
  const versions = useAgentConfigVersions(orgId, projectId, agent.id)
  const updateConfig = useUpdateAgentConfig(orgId, projectId, agent.id)
  const entries: ConfigVersionEntry[] = (versions.data?.pages ?? []).flatMap((page) =>
    page.data.map((version) => ({
      number: version.version,
      reason: version.reason,
      current: version.current,
      createdAt: version.created_at,
      config: version.config,
    })),
  )
  const latest = entries[0]
  if (!latest) return null

  return (
    <>
      <VersionHistoryButton
        version={latest.number}
        onClick={() => {
          setOpen(true)
        }}
      />
      <ConfigVersionHistory
        open={open}
        onOpenChange={setOpen}
        orgId={orgId}
        projectId={projectId}
        subject={agent.name || 'this agent'}
        entries={entries}
        status={versions.status}
        onRetry={() => {
          void versions.refetch()
        }}
        hasMore={versions.hasNextPage}
        loadingMore={versions.isFetchingNextPage}
        onLoadMore={() => {
          void versions.fetchNextPage()
        }}
        reasonLabel={agentConfigVersionReasonLabel}
        draft={
          canManage && draft
            ? {
                ...draft,
                onReview: () => {
                  setOpen(false)
                },
              }
            : undefined
        }
        restore={
          canManage
            ? {
                pending: updateConfig.isPending,
                onRestore: async (_entry, source) => {
                  try {
                    await updateConfig.mutateAsync({
                      source: source.source,
                      source_format: source.format,
                      expected_current_config_id: expectedCurrentConfigId,
                    })
                    setOpen(false)
                    onRestored()
                    return null
                  } catch (error) {
                    if (error instanceof ApiError && error.code === 'state_transition_conflict') {
                      return 'The agent’s configuration changed while you were viewing its history. Discard your changes to load the latest version, then try again.'
                    }
                    return error instanceof ApiError
                      ? error.message
                      : 'Couldn’t restore this version.'
                  }
                },
              }
            : undefined
        }
      />
    </>
  )
}
