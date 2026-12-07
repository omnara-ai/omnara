import type { AgentPanelSelection } from '@omnara/sdk'
import { useNavigate } from '@tanstack/react-router'

import { ArrowUpRight, SettingsIcon, X } from '@/components/icons'
import { Button } from '@/components/ui/button'

export function AgentPanelHeader({
  selection,
  settings,
  docked,
  onOpenAgent,
  onSettings,
  onClose,
}: {
  selection: AgentPanelSelection | undefined
  settings: boolean
  docked: boolean
  onOpenAgent: () => void
  onSettings: () => void
  onClose: () => void
}) {
  const navigate = useNavigate()
  return (
    <header className="flex shrink-0 items-center gap-2 border-b px-4 py-3">
      <div className="min-w-0 flex-1">
        {selection != null && (
          <>
            <p className="truncate text-sm font-medium">
              {selection.name === '' ? 'Your assistant' : selection.name}
            </p>
            <p className="text-muted-foreground truncate text-xs">
              {selection.scope.org_name} / {selection.scope.project_name}
            </p>
          </>
        )}
      </div>
      {selection != null && (
        <Button
          variant="ghost"
          size="icon"
          aria-label="Open agent"
          onClick={() => {
            onOpenAgent()
            void navigate({
              to: '/projects/$projectId/agents/$agentId/chat',
              params: { projectId: selection.scope.project_id, agentId: selection.agent_id },
            })
          }}
        >
          <ArrowUpRight className="size-4" />
        </Button>
      )}
      {selection != null && (
        <Button
          variant="ghost"
          size="icon"
          aria-label="Assistant settings"
          aria-pressed={settings}
          onClick={onSettings}
        >
          <SettingsIcon className="size-4" />
        </Button>
      )}
      {!docked && (
        <Button variant="ghost" size="icon" aria-label="Close assistant" onClick={onClose}>
          <X className="size-4" />
        </Button>
      )}
    </header>
  )
}
