import { use } from 'react'

import { AssistantLaunchContext } from '@/components/agent-panel/assistant-launch-context'
import { AuroraPanel } from '@/components/aurora/AuroraPanel'
import { Button } from '@/components/ui/button'

export function AssistantSlot() {
  const launch = use(AssistantLaunchContext)
  const membership = launch?.membership
  if (launch == null || membership == null || membership.assistant != null) return null

  return (
    <AuroraPanel className="flex flex-col items-start gap-4 p-5 sm:flex-row sm:items-center sm:justify-between sm:p-6">
      <div className="flex flex-col gap-1">
        <h2 className="type-card-title">Omnara assistant</h2>
        <p className="text-muted-foreground text-sm">Get help building your agents.</p>
      </div>
      <Button
        onClick={(event) => {
          launch.open(event.currentTarget)
        }}
      >
        {membership.assistant_setup_pending ? 'Open assistant' : 'Set up assistant'}
      </Button>
    </AuroraPanel>
  )
}
