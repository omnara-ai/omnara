import type { MemberAssistant } from '@omnara/sdk'
import { type HTMLAttributes, useRef } from 'react'

import { ArrowUturnLeftIcon, SettingsIcon, X } from '@/components/icons'
import { Button } from '@/components/ui/button'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'

import type { useAssistantDetails } from './useAssistantDetails'

export function AgentPanelHeader({
  details,
  assistant,
  settings,
  custom,
  dragHandle,
  onReset,
  onSettings,
  onClose,
}: {
  details: ReturnType<typeof useAssistantDetails>
  assistant: MemberAssistant | null
  settings: boolean
  custom: boolean
  dragHandle: HTMLAttributes<HTMLElement> | undefined
  onReset: () => void
  onSettings: () => void
  onClose: () => void
}) {
  const mover = useRef<HTMLButtonElement>(null)
  const name = details.agent?.agent.name
  function reset() {
    onReset()
    mover.current?.focus()
  }
  return (
    <header className="flex shrink-0 items-center gap-2 border-b px-4 py-1">
      <div className="relative min-w-0 flex-1 content-center self-stretch">
        {assistant != null && (
          <p className="min-h-5 truncate text-sm font-medium">
            {!details.isPending && (name == null || name === '' ? 'Your assistant' : name)}
          </p>
        )}
        {dragHandle && (
          <button
            ref={mover}
            type="button"
            aria-label="Move assistant"
            title="Drag or use the arrow keys to move, double-click to reset"
            className="focus-visible:ring-ring absolute inset-0 cursor-grab touch-none rounded-sm focus-visible:ring-2 active:cursor-grabbing"
            {...dragHandle}
            onDoubleClick={reset}
          />
        )}
      </div>
      {custom && (
        <Tooltip>
          <TooltipTrigger asChild>
            <Button
              variant="ghost"
              size="icon"
              aria-label="Reset size and position"
              onClick={reset}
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
