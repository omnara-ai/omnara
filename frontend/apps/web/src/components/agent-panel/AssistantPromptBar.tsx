import { use, useRef } from 'react'

import { AssistantLaunchContext } from '@/components/agent-panel/assistant-launch-context'
import { ArrowUp, Sparkles } from '@/components/icons'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { isImeComposing } from '@/lib/ime-composition'
import { cn } from '@/lib/utils'

import { assistantShortcut } from './useAssistantShortcut'

export function AssistantPromptBar() {
  const launch = use(AssistantLaunchContext)
  const input = useRef<HTMLInputElement>(null)
  const assistant = launch?.membership?.assistant
  if (launch == null || assistant == null) return null
  const { open, prepare, send, promptVisible, setOverviewLauncher } = launch

  return (
    <form
      key={assistant.agent_id}
      ref={setOverviewLauncher}
      data-assistant-surface
      inert={!promptVisible}
      className={cn(
        'bg-card text-card-foreground ring-ring/55 absolute inset-x-0 bottom-4 z-20 mx-auto w-[min(42rem,calc(100%-2rem))] rounded-full border p-1.5 shadow-lg has-[input:focus-visible]:ring-2 sm:w-[min(42rem,calc(100%-3rem))]',
        !promptVisible && 'invisible',
      )}
      onSubmit={(event) => {
        event.preventDefault()
        const form = event.currentTarget
        const field = input.current
        if (field == null) return
        const text = field.value
        const clearSent = () => {
          if (field.value === text) form.reset()
        }
        if (send?.(text, clearSent) === true) open(field)
      }}
    >
      <div data-floating-content className="flex items-center gap-1">
        <Button
          variant="ghost"
          size="icon"
          className="rounded-full"
          aria-label="Open assistant"
          aria-keyshortcuts={assistantShortcut}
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
          aria-label="Ask Omnara assistant"
          placeholder="Ask Omnara assistant…"
          autoComplete="off"
          enterKeyHint="send"
          className="flex-1 px-1"
          onFocus={prepare}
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
          disabled={send == null}
          icon={<ArrowUp className="size-4.5 stroke-2" />}
        />
      </div>
    </form>
  )
}
