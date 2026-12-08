import type { MemberAssistant } from '@omnara/sdk'
import { useNavigate } from '@tanstack/react-router'

import { ArrowUpRight, SettingsIcon, X } from '@/components/icons'
import { Button } from '@/components/ui/button'

import type { useAssistantDetails } from './useAssistantDetails'

export function AgentPanelHeader({
  orgName,
  details,
  assistant,
  settings,
  docked,
  onOpenAgent,
  onSettings,
  onClose,
}: {
  orgName: string
  details: ReturnType<typeof useAssistantDetails>
  assistant: MemberAssistant | null
  settings: boolean
  docked: boolean
  onOpenAgent: () => void
  onSettings: () => void
  onClose: () => void
}) {
  const navigate = useNavigate()
  const name = details.agent?.agent.name
  const projectName = details.project?.name
  return (
    <header className="flex shrink-0 items-center gap-2 border-b px-4 py-3">
      <div className="min-w-0 flex-1">
        {assistant != null && (
          <>
            <p className="min-h-5 truncate text-sm font-medium">
              {!details.isPending && (name == null || name === '' ? 'Your assistant' : name)}
            </p>
            <p className="text-muted-foreground truncate text-xs">
              {projectName == null ? orgName : `${orgName} / ${projectName}`}
            </p>
          </>
        )}
      </div>
      {assistant != null && (
        <Button
          variant="ghost"
          size="icon"
          aria-label="Open agent"
          onClick={() => {
            onOpenAgent()
            void navigate({
              to: '/projects/$projectId/agents/$agentId/chat',
              params: { projectId: assistant.project_id, agentId: assistant.agent_id },
            })
          }}
        >
          <ArrowUpRight className="size-4" />
        </Button>
      )}
      {assistant != null && (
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
