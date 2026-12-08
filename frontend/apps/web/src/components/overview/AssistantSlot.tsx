import { use } from 'react'

import { AssistantLaunchContext } from '@/components/agent-panel/assistant-launch-context'
import { AuroraPanel } from '@/components/aurora/AuroraPanel'
import { Button } from '@/components/ui/button'

export function AssistantSlot() {
  const launch = use(AssistantLaunchContext)
  if (launch == null) return null
  const { membership, open } = launch
  return (
    <AuroraPanel className="flex flex-col items-start gap-4 p-5 sm:flex-row sm:items-center sm:justify-between sm:p-6">
      <div className="flex flex-col gap-1">
        <h2 className="type-card-title">Omnara assistant</h2>
        <p className="text-muted-foreground text-sm">Get help building your agents.</p>
      </div>
      <Button
        onClick={(event) => {
          open(event.currentTarget)
        }}
      >
        {membership?.assistant === null && !membership.assistant_setup_pending
          ? 'Set up assistant'
          : 'Open assistant'}
      </Button>
    </AuroraPanel>
  )
}
