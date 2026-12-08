import type { MemberAssistant } from '@omnara/sdk'
import { type HTMLAttributes, useRef } from 'react'

import { ArrowUturnLeftIcon, SettingsIcon, X } from '@/components/icons'
import { Button } from '@/components/ui/button'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'

import type { useAssistantDetails } from './useAssistantDetails'

export function AgentPanelHeader({
  orgName,
  details,
  assistant,
  settings,
  custom,
  dragHandle,
  onReset,
  onSettings,
  onClose,
}: {
  orgName: string
  details: ReturnType<typeof useAssistantDetails>
  assistant: MemberAssistant | null
  settings: boolean
  custom: boolean
  dragHandle: HTMLAttributes<HTMLElement>
  onReset: () => void
  onSettings: () => void
  onClose: () => void
}) {
  const mover = useRef<HTMLButtonElement>(null)
  const name = details.agent?.agent.name
  const projectName = details.project?.name
  return (
    <header className="flex shrink-0 items-center gap-2 border-b px-4 py-3">
      <div className="relative min-w-0 flex-1 content-center self-stretch">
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
        <button
          ref={mover}
          type="button"
          aria-label="Move assistant"
          title="Drag or use the arrow keys to move"
          className="focus-visible:ring-ring absolute inset-0 cursor-grab touch-none rounded-sm focus-visible:ring-2 active:cursor-grabbing"
          {...dragHandle}
        />
      </div>
      {custom && (
        <Tooltip>
          <TooltipTrigger asChild>
            <Button
              variant="ghost"
              size="icon"
              aria-label="Reset size and position"
              onClick={() => {
                onReset()
                mover.current?.focus()
              }}
            >
              <ArrowUturnLeftIcon className="size-4" />
            </Button>
          </TooltipTrigger>
          <TooltipContent>Reset size and position</TooltipContent>
        </Tooltip>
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
      <Button variant="ghost" size="icon" aria-label="Close assistant" onClick={onClose}>
        <X className="size-4" />
      </Button>
    </header>
  )
}
