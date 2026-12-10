import { use, useRef } from 'react'

import {
  type AssistantLaunch,
  AssistantLaunchContext,
} from '@/components/agent-panel/assistant-launch-context'
import { ArrowUp, Sparkles } from '@/components/icons'
import { SkipWelcome } from '@/components/overview/SkipWelcome'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { isImeComposing } from '@/lib/ime-composition'
import { cn } from '@/lib/utils'

import { assistantShortcut } from './useAssistantShortcut'

export function AssistantPromptBar() {
  const launch = use(AssistantLaunchContext)
  const assistant = launch?.membership?.assistant
  if (launch == null || assistant == null) return null
  const welcome = launch.welcome.shown === true
  return (
    <div
      inert={!launch.promptVisible}
      className={cn(
        welcome
          ? 'absolute inset-x-0 top-12 bottom-0 z-20 flex overflow-y-auto p-4 sm:p-6'
          : 'contents',
        !launch.promptVisible && 'invisible',
      )}
    >
      <div className={welcome ? 'm-auto flex w-full max-w-2xl flex-col gap-6 py-8' : 'contents'}>
        {welcome && (
          <h1 className="type-title text-center text-balance">What would you like to build?</h1>
        )}
        <PromptForm key={assistant.agent_id} launch={launch} centered={welcome} />
        {welcome && <SkipWelcome welcome={launch.welcome} />}
      </div>
    </div>
  )
}

function PromptForm({ launch, centered }: { launch: AssistantLaunch; centered: boolean }) {
  const input = useRef<HTMLInputElement>(null)
  const { open, prepare, send, setOverviewLauncher } = launch

  return (
    <form
      ref={setOverviewLauncher}
      data-assistant-surface
      className={cn(
        'bg-card text-card-foreground ring-ring/55 rounded-full border p-1.5 shadow-lg has-[input:focus-visible]:ring-2',
        !centered &&
          'absolute inset-x-0 bottom-4 z-20 mx-auto w-[min(42rem,calc(100%-2rem))] sm:w-[min(42rem,calc(100%-3rem))]',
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
