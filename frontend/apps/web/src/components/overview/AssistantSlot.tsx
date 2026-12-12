import { use, useId, useLayoutEffect, useRef, useState } from 'react'

import {
  type AssistantLaunch,
  AssistantLaunchContext,
  AssistantSetupExpanded,
} from '@/components/agent-panel/assistant-launch-context'
import { assistantSetupClass } from '@/components/agent-panel/AssistantIntro'
import { AuroraPanel } from '@/components/aurora/AuroraPanel'
import { BrandMark } from '@/components/brand/OmnaraMark'
import { Button } from '@/components/ui/button'

export function AssistantSlot() {
  const launch = use(AssistantLaunchContext)
  if (launch?.setup == null) return null
  return <SetupCard launch={launch} />
}

function SetupCard({ launch }: { launch: AssistantLaunch }) {
  const { setup, setupBoundsRef, creating } = launch
  const ready = launch.membership != null || creating
  const [open, setOpen] = useState(false)
  const card = useRef<HTMLDivElement>(null)
  const body = useId()
  useLayoutEffect(() => {
    const element = card.current
    setupBoundsRef.current = null
    if (!creating || element == null) return
    const bounds = element.getBoundingClientRect()
    setupBoundsRef.current = bounds
    element.style.minHeight = `${String(bounds.height)}px`
    return () => {
      if (setupBoundsRef.current != null) setupBoundsRef.current = element.getBoundingClientRect()
      element.style.minHeight = ''
    }
  }, [creating, setupBoundsRef])
  return (
    <AuroraPanel ref={open ? card : null}>
      <div className="flex flex-wrap items-center gap-x-3 gap-y-4 p-4 sm:p-5">
        <BrandMark className="size-9" />
        <div className="min-w-0 flex-1">
          <h2 className="type-card-title">Omnara assistant</h2>
          <p className="text-muted-foreground text-sm">Get help building your agents.</p>
        </div>
        {ready && (
          <Button
            variant={open ? 'outline' : 'default'}
            size={open ? 'sm' : 'default'}
            className={open ? undefined : 'max-sm:w-full'}
            aria-expanded={open}
            aria-controls={body}
            onClick={() => {
              setupBoundsRef.current = null
              if (card.current) card.current.style.minHeight = ''
              setOpen(!open)
            }}
          >
            {open ? 'Close' : 'Set up assistant'}
          </Button>
        )}
      </div>
      <div id={body} hidden={ready && !open} className="border-t p-4 sm:p-5">
        <AssistantSetupExpanded value={open}>
          <div className={assistantSetupClass}>{setup}</div>
        </AssistantSetupExpanded>
      </div>
    </AuroraPanel>
  )
}
