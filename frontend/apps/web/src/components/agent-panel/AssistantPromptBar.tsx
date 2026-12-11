import { type RefObject, use, useId, useRef } from 'react'

import {
  type AssistantLaunch,
  AssistantLaunchContext,
} from '@/components/agent-panel/assistant-launch-context'
import { BrandMark } from '@/components/brand/OmnaraMark'
import { ArrowUp } from '@/components/icons'
import { IntegrationIcon } from '@/components/integrations/IntegrationIcon'
import { SkipWelcome } from '@/components/overview/SkipWelcome'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { isImeComposing } from '@/lib/ime-composition'
import { cn } from '@/lib/utils'

import { assistantShortcut } from './useAssistantShortcut'

const suggestions = [
  {
    label: 'What is Omnara?',
    description: 'Explore what you can build with agents.',
    icon: <BrandMark className="size-6" />,
    prompt: 'What is Omnara, and what can I build with it?',
  },
  {
    label: 'Build a Slack bot',
    description: 'Answer your team’s questions in Slack.',
    icon: <IntegrationIcon integrationKind="slack_thread" className="size-6" />,
    prompt: 'I want to build a Slack bot that answers my team’s questions.',
  },
  {
    label: 'Build a GitHub PR reviewer',
    description: 'Review code changes before you merge.',
    icon: <IntegrationIcon integrationKind="github_pr" className="size-6" />,
    prompt: 'I want to build a GitHub bot that reviews my pull requests.',
  },
  {
    label: 'Build a Discord bot',
    description: 'Help members find answers in your server.',
    icon: <IntegrationIcon integrationKind="discord_thread" className="size-6" />,
    prompt: 'I want to build a Discord bot for my community server.',
  },
]

export function AssistantPromptBar() {
  const launch = use(AssistantLaunchContext)
  const input = useRef<HTMLInputElement>(null)
  const assistant = launch?.membership?.assistant
  if (launch == null || assistant == null) return null
  const welcome = launch.welcome.shown === true
  return (
    <div
      data-assistant-surface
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
        <PromptForm key={assistant.agent_id} launch={launch} input={input} centered={welcome} />
        {welcome && <Suggestions input={input} />}
        {welcome && <SkipWelcome welcome={launch.welcome} />}
      </div>
    </div>
  )
}

function PromptForm({
  launch,
  input,
  centered,
}: {
  launch: AssistantLaunch
  input: RefObject<HTMLInputElement | null>
  centered: boolean
}) {
  const { open, prepare, send, setOverviewLauncher } = launch

  return (
    <form
      ref={setOverviewLauncher}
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
          icon={<BrandMark className="size-5" />}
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

function Suggestions({ input }: { input: RefObject<HTMLInputElement | null> }) {
  const id = useId()
  return (
    <div className="mx-auto grid w-full max-w-xl grid-cols-2 gap-3">
      {suggestions.map(({ label, description, icon, prompt }, index) => (
        <button
          key={label}
          type="button"
          aria-label={label}
          aria-describedby={`${id}-${index}`}
          className="bg-card text-card-foreground hover:bg-accent hover:text-accent-foreground control-focus control-transition type-control flex aspect-[9/4] w-full flex-col items-center justify-center gap-3 self-stretch rounded-lg border p-3 text-center text-balance"
          onClick={() => {
            const field = input.current
            if (field == null) return
            field.value = prompt
            field.focus()
            field.setSelectionRange(prompt.length, prompt.length)
          }}
        >
          {icon}
          <span className="flex flex-col gap-0.5">
            {label}
            <span id={`${id}-${index}`} className="text-muted-foreground type-caption">
              {description}
            </span>
          </span>
        </button>
      ))}
    </div>
  )
}
