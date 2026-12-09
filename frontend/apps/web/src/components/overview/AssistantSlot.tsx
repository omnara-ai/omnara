import { type ReactNode, use, useId, useState } from 'react'

import { AssistantLaunchContext } from '@/components/agent-panel/assistant-launch-context'
import { AuroraPanel } from '@/components/aurora/AuroraPanel'
import { ChevronDown } from '@/components/icons'
import { Button } from '@/components/ui/button'

export function AssistantSlot() {
  const launch = use(AssistantLaunchContext)
  if (launch?.setup == null) return null
  return <SetupCard setup={launch.setup} ready={launch.membership != null} />
}

function SetupCard({ setup, ready }: { setup: ReactNode; ready: boolean }) {
  const [expanded, setExpanded] = useState<boolean>()
  const body = useId()
  return (
    <AuroraPanel className="flex flex-col gap-5 p-5 sm:p-6">
      <div className="flex flex-col items-start gap-4 sm:flex-row sm:items-center sm:justify-between">
        <div className="flex flex-col gap-1">
          <h2 className="type-card-title">Omnara assistant</h2>
          <p className="text-muted-foreground text-sm">Get help building your agents.</p>
        </div>
        {ready && (
          <Button
            variant={expanded ? 'outline' : 'default'}
            aria-expanded={expanded ?? false}
            aria-controls={body}
            onClick={() => {
              setExpanded(!expanded)
            }}
          >
            Set up assistant
            <ChevronDown aria-hidden="true" className={expanded ? 'rotate-180' : undefined} />
          </Button>
        )}
      </div>
      <div id={body} hidden={ready && !expanded} className="max-w-lg">
        {(expanded !== undefined || !ready) && <div className="flex flex-col gap-4">{setup}</div>}
      </div>
    </AuroraPanel>
  )
}
