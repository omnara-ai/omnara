import { use, useRef } from 'react'

import { AssistantLaunchContext } from '@/components/agent-panel/assistant-launch-context'
import { AuroraPanel } from '@/components/aurora/AuroraPanel'
import { ArrowUp, Sparkles } from '@/components/icons'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { isImeComposing } from '@/lib/ime-composition'
import { cn } from '@/lib/utils'

export function AssistantSlot() {
  const launch = use(AssistantLaunchContext)
  const input = useRef<HTMLInputElement>(null)
  const membership = launch?.membership
  if (launch == null || membership == null) return null
  const { open, shown, setOverviewLauncher } = launch

  if (membership.assistant == null) {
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
          {membership.assistant_setup_pending ? 'Open assistant' : 'Set up assistant'}
        </Button>
      </AuroraPanel>
    )
  }

  return (
    <form
      key={membership.assistant.agent_id}
      ref={setOverviewLauncher}
      data-assistant-surface
      inert={shown}
      className={cn(
        'above-pinned-actions bg-card text-card-foreground ring-ring/55 fixed z-20 flex w-[min(42rem,100cqw)] items-center gap-1 self-center rounded-full border p-1.5 shadow-lg has-[input:focus-visible]:ring-2',
        shown && 'invisible',
      )}
      onSubmit={(event) => {
        event.preventDefault()
        if (input.current == null) return
        if (input.current.value.trim()) open(input.current, input.current.value)
      }}
    >
      <Button
        variant="ghost"
        size="icon"
        className="rounded-full"
        aria-label="Open assistant"
        title="Open assistant"
        icon={<Sparkles className="text-primary size-5" />}
        onClick={(event) => {
          open(event.currentTarget)
        }}
      />
      <Input
        ref={input}
        variant="embedded"
        name="message"
        aria-label="Ask Omnara"
        placeholder="Ask Omnara…"
        autoComplete="off"
        enterKeyHint="send"
        className="flex-1 px-1"
        onKeyDown={(event) => {
          if (event.key === 'Enter' && isImeComposing(event.nativeEvent)) event.preventDefault()
        }}
      />
      <Button
        type="submit"
        size="icon"
        className="rounded-full"
        aria-label="Send message"
        title="Send message"
        icon={<ArrowUp className="size-4.5 stroke-2" />}
      />
    </form>
  )
}
