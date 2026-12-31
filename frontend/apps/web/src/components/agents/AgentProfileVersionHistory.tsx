import { useAgentProfileVersions, useRestoreAgentProfileVersion } from '@omnara/react'
import { type AgentProfile, ApiError } from '@omnara/sdk'

import { ConfigVersionHistory } from '@/components/agents/ConfigVersionHistory'
import {
  type ConfigVersionDraft,
  type ConfigVersionEntry,
  profileVersionReasonLabel,
} from '@/components/agents/configVersions'
import { ClockIcon } from '@/components/icons'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { formatCount } from '@/lib/format'

/** The profile's version number, which opens its version history. */
export function VersionHistoryButton({
  version,
  onClick,
}: {
  version: number
  onClick: () => void
}) {
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <button
          type="button"
          aria-haspopup="dialog"
          className="text-muted-foreground hover:text-foreground control-focus control-transition inline-flex w-fit items-center gap-1 rounded-sm text-sm tabular-nums underline decoration-dotted underline-offset-4 hover:decoration-solid"
          onClick={onClick}
        >
          <ClockIcon className="size-3.5" aria-hidden="true" />
          Version {formatCount(version)}
        </button>
      </TooltipTrigger>
      <TooltipContent>View, compare, and restore versions</TooltipContent>
    </Tooltip>
  )
}

export function AgentProfileVersionHistory({
  open,
  onOpenChange,
  orgId,
  projectId,
  profile,
  canManage,
  draft,
  onRestored,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  orgId: string
  projectId: string
  profile: AgentProfile
  canManage: boolean
  draft?: ConfigVersionDraft
  onRestored: (profile: AgentProfile) => void
}) {
  const versions = useAgentProfileVersions(orgId, projectId, profile.id, { enabled: open })
  const restore = useRestoreAgentProfileVersion(orgId, projectId)
  const entries: ConfigVersionEntry[] = (versions.data?.pages ?? []).flatMap((page) =>
    page.data.map((version) => ({
      number: version.generation,
      reason: version.reason,
      current: version.current,
      createdAt: version.created_at,
      config: version.config,
    })),
  )

  return (
    <ConfigVersionHistory
      open={open}
      onOpenChange={onOpenChange}
      orgId={orgId}
      projectId={projectId}
      subject={profile.name}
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
      reasonLabel={profileVersionReasonLabel}
      draft={canManage ? draft : undefined}
      restore={
        canManage
          ? {
              pending: restore.isPending,
              onRestore: async (entry) => {
                try {
                  const restored = await restore.mutateAsync({
                    agentProfileID: profile.id,
                    generation: entry.number,
                    expected_current_config_id: profile.current_config_id,
                  })
                  onRestored(restored)
                  return null
                } catch (error) {
                  if (error instanceof ApiError && error.code === 'state_transition_conflict') {
                    return 'The profile changed while you were viewing its history. Close the history and reopen it to see the latest version.'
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
  )
}
