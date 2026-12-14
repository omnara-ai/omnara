import {
  type AgentChatScope,
  isAgentActive,
  useAgent,
  useAgentChat,
  useAgentConfig,
  useAgentProfileQuery,
  useCancelAgent,
  useCurrentActorId,
  useMe,
} from '@omnara/react'
import { Link, useMatchRoute, useNavigate, useParams, useSearch } from '@tanstack/react-router'
import { useRef, useState } from 'react'

import { agentPaneWidth } from '@/components/agents/agent-pane'
import { AgentConfigPanel, discardConfigEditsPrompt } from '@/components/agents/AgentConfigPanel'
import { AgentConversation } from '@/components/agents/AgentConversation'
import { AgentDock } from '@/components/agents/AgentDock'
import { AgentEventLog } from '@/components/agents/AgentEventLog'
import { AgentIcon } from '@/components/agents/AgentIcon'
import {
  AgentSidebar,
  AgentSidebarToggle,
  sidebarToggleActiveClass,
} from '@/components/agents/AgentSidebar'
import { webChatContext } from '@/components/agents/chat-context'
import { hasPendingMcpBuilderOAuthOutcome } from '@/components/agents/pendingMcpBuilderOAuth'
import { PillTabs } from '@/components/agents/PillTabs'
import { AgentTraces } from '@/components/agents/traces/AgentTraces'
import { SettingsIcon } from '@/components/icons'
import { PageBreadcrumb } from '@/components/layout/PageBreadcrumb'
import { Button } from '@/components/ui/button'
import { buttonVariants } from '@/components/ui/button-variants'
import { MessageScrollerProvider } from '@/components/ui/message-scroller'
import { SidebarProvider } from '@/components/ui/sidebar'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { agentIcon, profileIcon } from '@/lib/agent-icon'
import type { CssVariables } from '@/lib/css'
import { registerViewOnlyControl } from '@/lib/dashboard-page'
import { canManageOrg } from '@/lib/permissions'
import { useActiveOrg } from '@/lib/use-active-org'
import { useProjectPage } from '@/lib/use-project-page'
import { cn } from '@/lib/utils'

const agentDetailPollInterval = 5_000
const agentSidebarStyle: CssVariables = { '--sidebar-width': agentPaneWidth }

type AgentViewMode = 'events' | 'chat' | 'traces'

const viewTabs: { value: AgentViewMode; label: string }[] = [
  { value: 'events', label: 'Event log' },
  { value: 'chat', label: 'Chat' },
  { value: 'traces', label: 'Traces' },
]
const viewPaths = {
  events: '/projects/$projectId/agents/$agentId/events',
  chat: '/projects/$projectId/agents/$agentId/chat',
  traces: '/projects/$projectId/agents/$agentId/traces',
} as const

function useAgentViewMode(): AgentViewMode {
  const matchRoute = useMatchRoute()
  if (matchRoute({ to: viewPaths.chat })) return 'chat'
  if (matchRoute({ to: viewPaths.traces })) return 'traces'
  return 'events'
}

/** The agent's event log, chat or traces, whichever view the route names. */
function AgentViewBody({
  view,
  managedAssistant,
  chat,
  currentActorId,
  scope,
  tracesToolbar,
  initialTurnId,
  initialSpanId,
}: {
  view: AgentViewMode
  managedAssistant: boolean
  chat: ReturnType<typeof useAgentChat>
  currentActorId: ReturnType<typeof useCurrentActorId>
  scope: AgentChatScope
  tracesToolbar: HTMLElement | null
  initialTurnId?: string
  initialSpanId?: string
}) {
  const { orgID, projectID, agentID } = scope
  if (view === 'events')
    return <AgentEventLog chat={chat} orgId={orgID} projectId={projectID} agentId={agentID} />
  if (view === 'traces')
    return (
      <AgentTraces
        {...scope}
        toolbar={tracesToolbar}
        initialTurnId={initialTurnId}
        initialSpanId={initialSpanId}
      />
    )
  return (
    <AgentConversation
      managedAssistant={managedAssistant}
      chat={chat}
      currentActorId={currentActorId}
      {...scope}
    />
  )
}

export function AgentView() {
  const navigate = useNavigate()
  const view = useAgentViewMode()
  const { activeOrg } = useActiveOrg()
  const { project } = useProjectPage()
  const params = useParams({ strict: false })
  const projectId = params.projectId ?? ''
  const agentId = params.agentId ?? ''
  const scope = { orgID: activeOrg.id, projectID: projectId, agentID: agentId }
  const chat = useAgentChat(scope, { getContext: () => webChatContext(agent) })
  const { data } = useAgent(activeOrg.id, projectId, agentId, {
    refetchInterval: (detail) =>
      chat.isWorking ||
      detail?.mcp_connections.some((connection) => connection.state === 'initializing')
        ? agentDetailPollInterval
        : false,
  })
  const agent = data.agent
  const { data: agentConfig } = useAgentConfig(activeOrg.id, projectId, agent.current_config_id)
  const { data: profile } = useAgentProfileQuery(activeOrg.id, projectId, agent.agent_profile_id)
  const { data: me } = useMe()
  const cancelAgent = useCancelAgent(activeOrg.id, projectId, agentId)
  const currentActorId = useCurrentActorId(activeOrg.id, projectId, me.user.id)
  const canOperate = project?.access.can_operate ?? false
  const search = useSearch({ strict: false })
  // The traces view puts its turn picker here, in line with the view tabs.
  const [tracesToolbar, setTracesToolbar] = useState<HTMLDivElement | null>(null)
  const [restoringOAuth, setRestoringOAuth] = useState(
    () => search.config !== true && hasPendingMcpBuilderOAuthOutcome(),
  )
  const configOpen = search.config === true || restoringOAuth
  const configDirty = useRef<boolean>(null)
  function closeConfig() {
    configDirty.current = false
    setRestoringOAuth(false)
    if (search.config) {
      void navigate({
        to: viewPaths[view],
        params: { projectId, agentId },
        search: (previous) => ({ ...previous, config: undefined }),
        replace: true,
        ignoreBlocker: true,
      })
    }
  }

  return (
    <SidebarProvider className="h-full min-h-0 overflow-hidden" style={agentSidebarStyle}>
      <MessageScrollerProvider key={agentId} autoScroll>
        <div
          className={cn(
            'mx-auto flex h-full w-full min-w-0 flex-1 flex-col overflow-hidden',
            // A trace needs the room for its waterfall and attribute values.
            view === 'traces' && !configOpen ? 'max-w-7xl px-4' : 'max-w-5xl',
          )}
          style={{ contain: 'paint' }}
        >
          <header className="shrink-0 pb-4">
            <div className="flex min-w-0 items-center justify-between gap-2">
              <PageBreadcrumb
                items={[
                  {
                    id: 'agents',
                    label: 'Agents',
                    to: '/projects/$projectId/agents' as const,
                    params: { projectId },
                  },
                  ...(profile
                    ? [
                        {
                          id: 'profile',
                          label: profile.name,
                          to: '/projects/$projectId/agent-profiles/$profileId/configuration' as const,
                          params: { projectId, profileId: profile.id },
                          icon: (
                            <AgentIcon
                              icon={profileIcon(profile.id)}
                              className="size-4 rounded-[2px]"
                            />
                          ),
                        },
                      ]
                    : []),
                  {
                    id: 'agent',
                    label: agent.name || 'Agent',
                    icon: (
                      <AgentIcon
                        icon={agentIcon(agent.agent_profile_id, agent.id)}
                        animated={isAgentActive(agent)}
                        className="size-4 rounded-[2px]"
                      />
                    ),
                  },
                ]}
              />
              {/* Padded so the picker's focus ring is not clipped by the page column. */}
              <div ref={setTracesToolbar} className="flex min-w-0 items-center gap-3 py-1" />
              <div className="ml-auto flex shrink-0 items-center gap-2">
                <AgentViewTabs
                  hidden={configOpen}
                  view={view}
                  projectId={projectId}
                  agentId={agentId}
                />
                {agent.current_config_id !== undefined && (
                  <AgentConfigToggle
                    open={configOpen}
                    view={view}
                    projectId={projectId}
                    agentId={agentId}
                    onClose={() => {
                      if (configDirty.current && !window.confirm(discardConfigEditsPrompt)) return
                      closeConfig()
                    }}
                  />
                )}
                <AgentSidebarToggle />
              </div>
            </div>
          </header>

          {configOpen ? (
            <main className="min-h-0 flex-1 overflow-y-auto">
              <AgentConfigPanel
                orgId={activeOrg.id}
                projectId={projectId}
                agent={agent}
                managed={data.managed}
                canManage={project?.access.can_manage ?? false}
                dirtyRef={configDirty}
                onClose={closeConfig}
              />
            </main>
          ) : (
            <main className="min-h-0 flex-1">
              <AgentViewBody
                managedAssistant={data.managed}
                view={view}
                chat={chat}
                currentActorId={currentActorId}
                scope={scope}
                tracesToolbar={tracesToolbar}
                initialTurnId={search.turn}
                initialSpanId={search.span}
              />
            </main>
          )}

          <div
            className={cn(
              'mx-auto grid w-full max-w-3xl shrink-0 gap-3 pt-3',
              !configOpen && 'pinned-actions',
            )}
          >
            <AgentDock
              archived={agent.state === 'archived'}
              scope={scope}
              chat={chat}
              cancel={cancelAgent}
              model={agentConfig?.model}
              canOperate={canOperate}
              showRequests={!configOpen}
              hidden={view !== 'chat' || configOpen}
            />
          </div>
        </div>
      </MessageScrollerProvider>
      <AgentSidebar
        orgId={activeOrg.id}
        projectId={projectId}
        agent={agent}
        machineIds={data.machine_ids}
        mcpConnections={data.mcp_connections}
        profile={profile}
        canManage={project?.access.can_manage ?? false}
        canOperate={canOperate}
        canManageBudget={canManageOrg(activeOrg.role)}
      />
    </SidebarProvider>
  )
}

function AgentConfigToggle({
  open,
  view,
  projectId,
  agentId,
  onClose,
}: {
  open: boolean
  view: AgentViewMode
  projectId: string
  agentId: string
  onClose: () => void
}) {
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span className="inline-flex">
          {open ? (
            <Button
              size="icon"
              variant="ghost"
              aria-label="Agent configuration"
              className={cn('text-muted-foreground', sidebarToggleActiveClass)}
              onClick={onClose}
            >
              <SettingsIcon />
            </Button>
          ) : (
            <Link
              ref={registerViewOnlyControl}
              to={viewPaths[view]}
              params={{ projectId, agentId }}
              search={(previous) => ({ ...previous, config: true })}
              replace
              aria-label="Agent configuration"
              className={cn(
                buttonVariants({ variant: 'ghost', size: 'icon' }),
                'text-muted-foreground',
              )}
            >
              <SettingsIcon />
            </Link>
          )}
        </span>
      </TooltipTrigger>
      <TooltipContent>Agent configuration</TooltipContent>
    </Tooltip>
  )
}

function AgentViewTabs({
  hidden,
  view,
  projectId,
  agentId,
}: {
  hidden: boolean
  view: AgentViewMode
  projectId: string
  agentId: string
}) {
  const navigate = useNavigate()
  if (hidden) return null
  return (
    <PillTabs
      value={view}
      tabs={viewTabs}
      onValueChange={(nextView) => {
        void navigate({
          to: viewPaths[nextView],
          params: { projectId, agentId },
        })
      }}
    />
  )
}
