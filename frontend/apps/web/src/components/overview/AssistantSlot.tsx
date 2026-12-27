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
import { CollapseBody } from '@/components/ui/collapse-body'

export function AssistantSlot() {
  const launch = use(AssistantLaunchContext)
  if (launch?.setup == null) return null
  return <SetupCard launch={launch} />
}

function SetupCard({ launch }: { launch: AssistantLaunch }) {
  const { setup, activeSetupRef, creating } = launch
  const ready = launch.membership != null || creating
  const [open, setOpen] = useState(false)
  const expanded = open || !ready
  const card = useRef<HTMLDivElement>(null)
  const body = useId()
  useLayoutEffect(() => {
    const element = card.current
    const session = activeSetupRef.current
    if (!element || !session) return
    if (creating) element.style.minHeight = `${String(element.getBoundingClientRect().height)}px`
    return () => {
      session.bounds = element.getBoundingClientRect()
      element.style.minHeight = ''
    }
  }, [open, creating, activeSetupRef])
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
            className="max-sm:w-full sm:min-w-40"
            aria-expanded={open}
            aria-controls={body}
            onClick={() => {
              activeSetupRef.current = open ? null : {}
              setOpen(!open)
            }}
          >
            {open ? 'Close' : 'Set up assistant'}
          </Button>
        )}
      </div>
      <CollapseBody open={expanded}>
        <div
          id={body}
          inert={!expanded}
          className="border-t p-4 motion-safe:transition-opacity motion-safe:duration-200 sm:p-5 [&[inert]]:opacity-0"
        >
          <AssistantSetupExpanded value={open}>
            <div className={assistantSetupClass}>{setup}</div>
          </AssistantSetupExpanded>
        </div>
      </CollapseBody>
    </AuroraPanel>
  )
}
