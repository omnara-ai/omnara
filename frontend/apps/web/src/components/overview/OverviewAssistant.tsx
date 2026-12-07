import { useContext } from 'react'

import { AssistantContext } from '@/components/agent-panel/assistant-context'
import { cn } from '@/lib/utils'

export function AssistantHome({ setup }: { setup: boolean }) {
  const { setDock } = useContext(AssistantContext)
  return (
    <section
      ref={setDock}
      aria-label="Assistant"
      className={cn(
        'bg-card min-w-0 overflow-hidden rounded-xl border',
        setup
          ? 'm-auto w-full max-w-md shrink-0'
          : 'flex h-[70svh] min-h-0 flex-col contain-inline-size lg:h-auto lg:flex-1',
      )}
    />
  )
}
