import { type ReactNode, use, useId, useState } from 'react'

import {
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
  return <SetupCard setup={launch.setup} ready={launch.membership != null} />
}

function SetupCard({ setup, ready }: { setup: ReactNode; ready: boolean }) {
  const [open, setOpen] = useState(false)
  const body = useId()
  return (
    <AuroraPanel>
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
