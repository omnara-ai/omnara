import {
  useAgentProfile,
  useAgentProfileUsage,
  useCreateAgent,
  useCronTriggers,
  useDeleteAgentProfile,
} from '@omnara/react'
import { type AgentProfile, ApiError } from '@omnara/sdk'
import { useLocation, useNavigate, useParams } from '@tanstack/react-router'
import { type ReactNode, type Ref, useRef, useState } from 'react'

import type { AgentConfigMode } from '@/components/agents/agentConfigModeMachine'
import type { VersionSource } from '@/components/agents/agentConfigVersionDiff'
import { AgentIcon } from '@/components/agents/AgentIcon'
import {
  type AgentConfigDraftHandle,
  AgentProfileConfigEditor,
} from '@/components/agents/AgentProfileConfigEditor'
import { AgentProfileNameHeading } from '@/components/agents/AgentProfileNameHeading'
import {
  AgentProfileVersionHistory,
  VersionHistoryButton,
} from '@/components/agents/AgentProfileVersionHistory'
import { AgentsSection } from '@/components/agents/AgentsSection'
import { CreateCronTriggerDialog } from '@/components/agents/CronTriggerDialog'
import { CronTriggersList } from '@/components/agents/CronTriggersSection'
import { InsufficientCreditsMessage } from '@/components/agents/InsufficientCreditsMessage'
import { PillTabs } from '@/components/agents/PillTabs'
import { FiltersMenu } from '@/components/data-table/FiltersMenu'
import { TriangleAlert } from '@/components/icons'
import { PageBreadcrumb } from '@/components/layout/PageBreadcrumb'
import { Button } from '@/components/ui/button'
import { BudgetCard } from '@/components/usage/BudgetCard'
import {
  defaultUsageDays,
  defaultUsageRange,
  isDefaultUsageRange,
  useCurrentUsageRange,
} from '@/components/usage/usage-date-range'
import { UsageDateRangeMenu } from '@/components/usage/UsageDateRangeMenu'
import { UsageReportView } from '@/components/usage/UsageReport'
import { UsageTimeseriesPanel } from '@/components/usage/UsageTimeseriesPanel'
import { useProjectDirectory } from '@/hooks/use-project-directory'
import { profileIcon } from '@/lib/agent-icon'
import { isInsufficientCreditsError } from '@/lib/insufficient-credits'
import { canManageOrg } from '@/lib/permissions'
import { useActiveOrg } from '@/lib/use-active-org'
import { useWebConfig } from '@/lib/web-config'

type ProfileTab = 'configuration' | 'schedules' | 'agents' | 'usage'

const profileTabs = [
  {
    value: 'configuration',
    label: 'Configuration',
    to: '/projects/$projectId/agent-profiles/$profileId/configuration',
  },
  {
    value: 'schedules',
    label: 'Schedules',
    to: '/projects/$projectId/agent-profiles/$profileId/schedules',
  },
  { value: 'agents', label: 'Agents', to: '/projects/$projectId/agent-profiles/$profileId/agents' },
  { value: 'usage', label: 'Usage', to: '/projects/$projectId/agent-profiles/$profileId/usage' },
] as const satisfies readonly { value: ProfileTab; label: string; to: string }[]

export function AgentProfileView() {
  const { activeOrg } = useActiveOrg()
  const params = useParams({ strict: false })
  const projectId = params.projectId ?? ''
  const profileId = params.profileId ?? ''
  const { data: profile } = useAgentProfile(activeOrg.id, projectId, profileId)

  return <ProfileView key={profile.id} profile={profile} projectId={projectId} />
}

function ProfileView({ profile, projectId }: { profile: AgentProfile; projectId: string }) {
  const { activeOrg } = useActiveOrg()
  const { loaded, isLoaded } = useProjectDirectory(activeOrg.id)
  const project = loaded.get(projectId)
  // Show actions while the project list is still loading (or failed) rather than waiting
  // on it; once every project has loaded, a project missing from it means no access.
  const canOperate = project?.access.can_operate ?? !isLoaded
  const canManage = project?.access.can_manage ?? !isLoaded

  const navigate = useNavigate()
  const pathname = useLocation({ select: (location) => location.pathname })
  const tab: ProfileTab =
    profileTabs.find((option) => pathname.endsWith(`/${option.value}`))?.value ?? 'configuration'
  const [addCronOpen, setAddCronOpen] = useState(false)
  const [configDirty, setConfigDirty] = useState(false)
  const editorRef = useRef<AgentConfigDraftHandle>(null)
  const [historyOpen, setHistoryOpen] = useState(false)
  // Snapshot of the editor's draft while the modal history is open; only the
  // history itself changes the draft until it closes.
  const [historyDraft, setHistoryDraft] = useState<VersionSource | null>(null)

  function openHistory() {
    setHistoryDraft(editorRef.current?.draft() ?? null)
    setHistoryOpen(true)
  }

  function reviewDraft() {
    setHistoryOpen(false)
    if (tab !== 'configuration') {
      void navigate({
        to: '/projects/$projectId/agent-profiles/$profileId/configuration',
        params: { projectId, profileId: profile.id },
      })
    }
  }

  const { launch, launchError, launchPending, remove } = useProfileActions(
    activeOrg.id,
    projectId,
    profile,
    configDirty,
  )

  const launchButton = (label: string) =>
    canOperate && (
      <Button
        size="sm"
        disabled={launchPending}
        loading={launchPending}
        onClick={() => void launch()}
      >
        {label}
      </Button>
    )

  return (
    <div className="mx-auto flex w-full max-w-5xl flex-col gap-6">
      <header className="flex flex-col gap-4">
        <PageBreadcrumb
          items={[
            {
              id: 'agents',
              label: 'Agents',
              to: '/projects/$projectId/agents' as const,
              params: { projectId },
            },
            {
              id: 'profile',
              label: profile.name,
              icon: <AgentIcon icon={profileIcon(profile.id)} className="size-4 rounded-[2px]" />,
            },
          ]}
        />
        <LaunchAlert error={launchError} />
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div className="flex min-w-0 items-center gap-3">
            <AgentIcon icon={profileIcon(profile.id)} />
            <div className="flex min-w-0 flex-col gap-1">
              <AgentProfileNameHeading
                orgId={activeOrg.id}
                projectId={projectId}
                profile={profile}
                canManage={canManage}
              />
              <VersionHistoryButton version={profile.current_generation} onClick={openHistory} />
            </div>
          </div>
          <div className="flex items-center gap-2">{launchButton('Launch')}</div>
        </div>
        <PillTabs
          value={tab}
          onValueChange={(value) => {
            const next = profileTabs.find((option) => option.value === value)
            if (!next) return
            void navigate({ to: next.to, params: { projectId, profileId: profile.id } })
          }}
          tabs={[...profileTabs]}
        />
      </header>

      <div className={tab === 'configuration' ? 'contents' : 'hidden'}>
        <ConfigurationTab
          editorRef={editorRef}
          orgId={activeOrg.id}
          projectId={projectId}
          profile={profile}
          canManage={canManage}
          onDirtyChange={setConfigDirty}
          onDelete={remove}
        />
      </div>
      {tab === 'schedules' && (
        <SchedulesTab
          orgId={activeOrg.id}
          projectId={projectId}
          profileId={profile.id}
          canManage={canManage}
          onAdd={() => {
            setAddCronOpen(true)
          }}
          beforeRun={() =>
            !configDirty ||
            window.confirm(
              'You have unsaved configuration changes. Running a schedule uses the last saved revision. Continue?',
            )
          }
        />
      )}
      {tab === 'agents' && (
        <AgentsSection
          orgId={activeOrg.id}
          projectId={projectId}
          canManage={canManage}
          profileId={profile.id}
          emptyMessage="No agents from this profile yet. Launch one to get started."
          emptyAction={launchButton('Launch agent')}
        />
      )}
      {tab === 'usage' && (
        <ProfileUsageTab
          orgId={activeOrg.id}
          projectId={projectId}
          profileId={profile.id}
          canManageBudget={canManageOrg(activeOrg.role)}
          emptyAction={launchButton('Launch agent')}
        />
      )}

      <AgentProfileVersionHistory
        open={historyOpen}
        onOpenChange={setHistoryOpen}
        orgId={activeOrg.id}
        projectId={projectId}
        profile={profile}
        canManage={canManage}
        draft={
          historyDraft
            ? {
                source: historyDraft,
                dirty: configDirty,
                onChange: (source) => {
                  editorRef.current?.replaceDraft(source)
                  setHistoryDraft({ source, format: historyDraft.format })
                },
                onReview: reviewDraft,
              }
            : undefined
        }
        onRestored={(restored) => {
          // The editor reloads from the restored config, discarding any draft.
          setHistoryDraft({
            source: restored.current_config.source ?? '',
            format: restored.current_config.source_format ?? 'yaml',
          })
        }}
      />

      {canManage && addCronOpen && (
        <CreateCronTriggerDialog
          open
          onOpenChange={setAddCronOpen}
          orgId={activeOrg.id}
          projectId={projectId}
          target={{ type: 'profile', agent_profile_id: profile.id }}
          targetLabel={profile.name}
        />
      )}
    </div>
  )
}

function ConfigurationTab({
  editorRef,
  orgId,
  projectId,
  profile,
  canManage,
  onDirtyChange,
  onDelete,
}: {
  editorRef: Ref<AgentConfigDraftHandle>
  orgId: string
  projectId: string
  profile: AgentProfile
  canManage: boolean
  onDirtyChange: (dirty: boolean) => void
  onDelete: () => void
}) {
  const [resetNonce, setResetNonce] = useState(0)
  const [preferredMode, setPreferredMode] = useState<AgentConfigMode>('builder')

  return (
    <AgentProfileConfigEditor
      ref={editorRef}
      key={`${profile.current_config_id}:${resetNonce}`}
      orgId={orgId}
      projectId={projectId}
      profile={profile}
      canManage={canManage}
      preferredMode={preferredMode}
      onModeChange={setPreferredMode}
      onDirtyChange={onDirtyChange}
      onDiscard={() => {
        setResetNonce((nonce) => nonce + 1)
      }}
      onDelete={onDelete}
    />
  )
}

function ProfileUsageTab({
  orgId,
  projectId,
  profileId,
  canManageBudget,
  emptyAction,
}: {
  orgId: string
  projectId: string
  profileId: string
  canManageBudget: boolean
  emptyAction: ReactNode
}) {
  const [selectedRange, setSelectedRange] = useState(defaultUsageRange)
  const range = useCurrentUsageRange(selectedRange)
  // Subagents launched by the profile's agents count toward its usage, as on its card.
  const [includeSubagents, setIncludeSubagents] = useState(true)
  const query = useAgentProfileUsage(orgId, projectId, profileId, {
    ...range.window,
    includeSubagents,
  })
  return (
    <div className="flex flex-col gap-4">
      <div className="flex justify-end gap-2">
        <UsageDateRangeMenu value={range} onChange={setSelectedRange} />
        <FiltersMenu subagents={{ checked: includeSubagents, onChange: setIncludeSubagents }} />
      </div>
      <UsageReportView
        query={query}
        budget={
          canManageBudget && (
            <BudgetCard
              orgId={orgId}
              scope={{ type: 'profile', project_id: projectId, agent_profile_id: profileId }}
            />
          )
        }
        chart={
          <UsageTimeseriesPanel
            orgId={orgId}
            filters={{
              ...range.window,
              interval: range.interval,
              projectIDs: [projectId],
              agentProfileIDs: [profileId],
              includeSubagents,
            }}
          />
        }
        emptyMessage={
          !isDefaultUsageRange(range)
            ? 'No model usage from this profile in this time range.'
            : `No model usage from this profile in the last ${String(defaultUsageDays)} days. Launch an agent and send it a message to get started.`
        }
        emptyAction={isDefaultUsageRange(range) && emptyAction}
      />
    </div>
  )
}

interface ProfileTabProps {
  orgId: string
  projectId: string
  profileId: string
  canManage: boolean
  onAdd: () => void
  beforeRun: () => boolean
}

function SchedulesTab({
  orgId,
  projectId,
  profileId,
  canManage,
  onAdd,
  beforeRun,
}: ProfileTabProps) {
  // Shares the list's cached query; while it's empty, the empty state offers the button.
  const triggers = useCronTriggers(orgId, projectId, { filters: { agent_profile_id: profileId } })
  const hasTriggers = (triggers.data?.pages[0]?.data.length ?? 0) > 0
  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <p className="text-muted-foreground text-sm">Launch new agents on a schedule</p>
        {canManage && hasTriggers && (
          <Button size="sm" variant="outline" onClick={onAdd}>
            Add cron schedule
          </Button>
        )}
      </div>
      <CronTriggersList
        orgId={orgId}
        projectId={projectId}
        canManage={canManage}
        filters={{ agent_profile_id: profileId }}
        beforeRun={beforeRun}
        emptyMessage={
          canManage
            ? 'No schedules yet. Add a cron schedule to launch a new agent from this profile on a recurring cadence.'
            : 'No schedules yet.'
        }
        emptyAction={
          canManage && (
            <Button size="sm" variant="outline" onClick={onAdd}>
              Add cron schedule
            </Button>
          )
        }
      />
    </div>
  )
}

function useProfileActions(
  orgId: string,
  projectId: string,
  profile: AgentProfile,
  configDirty: boolean,
) {
  const [launchError, setLaunchError] = useState<ApiError>()
  const createAgent = useCreateAgent(orgId, projectId)
  const deleteProfile = useDeleteAgentProfile(orgId, projectId)
  const navigate = useNavigate()

  async function launch() {
    if (
      configDirty &&
      !window.confirm(
        'You have unsaved configuration changes. Launch uses the last saved revision. Continue?',
      )
    ) {
      return
    }
    setLaunchError(undefined)
    try {
      const launched = await createAgent.mutateAsync({
        profile: profile.id,
      })
      await navigate({
        to: '/projects/$projectId/agents/$agentId',
        params: { projectId, agentId: launched.agent.id },
        ignoreBlocker: true,
      })
    } catch (error) {
      if (isInsufficientCreditsError(error)) {
        setLaunchError(error)
      } else {
        window.alert(error instanceof ApiError ? error.message : 'Could not launch agent')
      }
    }
  }

  function remove() {
    if (!window.confirm(`Delete agent profile ${profile.name}?`)) return
    deleteProfile.mutate(profile.id, {
      onSuccess: () => {
        void navigate({
          to: '/projects/$projectId/agents',
          params: { projectId },
          ignoreBlocker: true,
        })
      },
      onError: (error) => {
        window.alert(error instanceof ApiError ? error.message : 'Could not delete agent profile')
      },
    })
  }

  return { launch, launchError, launchPending: createAgent.isPending, remove }
}

function LaunchAlert({ error }: { error: ApiError | undefined }) {
  const { data: webConfig } = useWebConfig()
  if (!error) return null
  return (
    <div
      className="border-destructive/30 bg-destructive/5 text-destructive flex items-start gap-2 rounded-md border px-3 py-2 text-sm"
      role="alert"
    >
      <TriangleAlert className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
      {webConfig?.billingURL ? (
        <InsufficientCreditsMessage billingHref={webConfig.billingHref} />
      ) : (
        error.message
      )}
    </div>
  )
}
