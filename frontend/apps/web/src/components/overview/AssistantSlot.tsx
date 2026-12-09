import { type ReactNode, use, useRef, useState } from 'react'

import { AssistantLaunchContext } from '@/components/agent-panel/assistant-launch-context'
import { AssistantIntro } from '@/components/agent-panel/AssistantIntro'
import { AuroraPanel } from '@/components/aurora/AuroraPanel'
import { BrandMark } from '@/components/brand/OmnaraMark'
import { Button } from '@/components/ui/button'

export function AssistantSlot() {
  const launch = use(AssistantLaunchContext)
  if (launch?.setup == null) return null
  return <SetupCard setup={launch.setup} ready={launch.membership != null} />
}

function SetupCard({ setup, ready }: { setup: ReactNode; ready: boolean }) {
  const [started, setStarted] = useState(false)
  const heading = useRef<HTMLHeadingElement>(null)
  return (
    <AuroraPanel className="pt-7 pb-2">
      <BrandMark className="mx-auto size-9" />
      <AssistantIntro title="Omnara assistant" ref={heading}>
        {started || !ready ? (
          setup
        ) : (
          <Button
            onClick={() => {
              heading.current?.focus()
              setStarted(true)
            }}
          >
            Set up assistant
          </Button>
        )}
      </AssistantIntro>
    </AuroraPanel>
  )
}
