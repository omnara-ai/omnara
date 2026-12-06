import { useContext } from 'react'

import { AssistantContext } from '@/components/agent-panel/assistant-context'

export function AssistantHome() {
  const { setDock } = useContext(AssistantContext)
  return (
    <section
      ref={setDock}
      aria-label="Assistant"
      className="bg-card flex h-[70svh] min-h-0 min-w-0 flex-col overflow-hidden rounded-xl border contain-inline-size lg:h-auto lg:flex-1"
    />
  )
}
