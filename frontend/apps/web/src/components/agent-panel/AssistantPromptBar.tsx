import { use, useId, useRef } from 'react'

import {
  type AssistantLaunch,
  AssistantLaunchContext,
} from '@/components/agent-panel/assistant-launch-context'
import { AttachmentStrip } from '@/components/agents/AttachmentStrip'
import { BrandMark } from '@/components/brand/OmnaraMark'
import { ArrowUp, MessageCircleQuestion } from '@/components/icons'
import { IntegrationIcon } from '@/components/integrations/IntegrationIcon'
import { CopySetupPrompt } from '@/components/overview/CopySetupPrompt'
import { SkipWelcome } from '@/components/overview/SkipWelcome'
import { Button } from '@/components/ui/button'
import { Textarea } from '@/components/ui/textarea'
import { isImeComposing } from '@/lib/ime-composition'
import { cn } from '@/lib/utils'

import { useAssistantDraft } from './assistant-drafts'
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
        <Prompt key={assistant.agent_id} launch={launch} welcome={welcome} />
        {welcome && <CopySetupPrompt />}
        {welcome && <SkipWelcome welcome={launch.welcome} />}
      </div>
    </div>
  )
}

const disabledReasons = {
  archived: 'This assistant is archived',
  'read-only': 'You have read-only access',
  unavailable: 'Assistant unavailable',
}

function Prompt({ launch, welcome }: { launch: AssistantLaunch; welcome: boolean }) {
  const { access, open, prepare, send, overviewLauncher } = launch
  const disabled = access != null && access !== 'operate'
  const disabledReason = disabled ? disabledReasons[access] : undefined
  const input = useRef<HTMLTextAreaElement>(null)
  const [{ text, attachments, operation }, setDraft] = useAssistantDraft().draft
  const setText = (text: string) => {
    setDraft((current) => ({ ...current, text }))
  }

  return (
    <>
      <form
        ref={overviewLauncher}
        className={cn(
          'bg-card text-card-foreground ring-ring/55 rounded-[1.7rem] border p-1.5 shadow-lg has-[textarea:focus-visible]:ring-2',
          !welcome &&
            'absolute inset-x-0 bottom-4 z-20 mx-auto w-[min(42rem,calc(100%-2rem))] sm:w-[min(42rem,calc(100%-3rem))]',
        )}
        onSubmit={(event) => {
          event.preventDefault()
          if (input.current && send?.()) open(input.current)
        }}
      >
        {!disabled && (
          <AttachmentStrip
            attachments={attachments}
            disabled={operation != null}
            onRemove={(id) => {
              setDraft((current) => ({
                ...current,
                attachments: current.attachments.filter((file) => file.id !== id),
              }))
            }}
          />
        )}
        <div data-floating-content className="flex items-center gap-1">
          <Button
            type="button"
            variant="ghost"
            size="icon"
            className="text-muted-foreground rounded-full"
            aria-label="Open chat"
            aria-keyshortcuts={assistantShortcut}
            title="Open chat"
            icon={<MessageCircleQuestion className="size-5" />}
            onClick={(event) => {
              open(event.currentTarget)
            }}
          />
          <Textarea
            rows={1}
            readOnly={operation === 'send'}
            ref={input}
            variant="embedded"
            name="message"
            aria-label="Ask Omnara assistant"
            aria-description={disabledReason}
            placeholder={disabledReason ?? 'Ask Omnara assistant…'}
            disabled={disabled}
            autoComplete="off"
            enterKeyHint="send"
            className="max-h-32 min-h-10 min-w-0 flex-1 resize-none px-1 py-2 leading-6 disabled:opacity-100"
            value={disabled ? '' : text}
            onChange={(event) => {
              setText(event.target.value)
            }}
            onFocus={prepare}
            onKeyDown={(event) => {
              if (event.key === 'Enter' && !event.shiftKey && !isImeComposing(event.nativeEvent)) {
                event.preventDefault()
                event.currentTarget.form?.requestSubmit()
              }
            }}
          />
          <Button
            type="submit"
            size="icon"
            className="rounded-full"
            aria-label="Send message"
            title="Send message"
            disabled={send == null || (text.trim() === '' && attachments.length === 0)}
            icon={<ArrowUp className="size-4.5 stroke-2" />}
          />
        </div>
      </form>
      {welcome && (
        <Suggestions
          disabled={disabled || operation != null}
          onSelect={(prompt) => {
            setText(prompt)
            input.current?.focus()
            input.current?.setSelectionRange(prompt.length, prompt.length)
          }}
        />
      )}
    </>
  )
}

function Suggestions({
  disabled,
  onSelect,
}: {
  disabled: boolean
  onSelect: (prompt: string) => void
}) {
  const id = useId()
  return (
    <div className="mx-auto grid w-full max-w-xl grid-cols-2 gap-3">
      {suggestions.map(({ label, description, icon, prompt }, index) => (
        <button
          key={label}
          type="button"
          disabled={disabled}
          aria-label={label}
          aria-describedby={`${id}-${index}`}
          className="bg-card text-card-foreground hover:bg-accent hover:text-accent-foreground control-focus control-transition type-control flex aspect-[9/4] w-full flex-col items-center justify-center gap-3 self-stretch rounded-lg border p-3 text-center text-balance disabled:pointer-events-none disabled:opacity-50"
          onClick={() => {
            onSelect(prompt)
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
