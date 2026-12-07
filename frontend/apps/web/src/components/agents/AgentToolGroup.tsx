import { type AgentChatScope, type OmnaraUIMessage, useProgramToolCalls } from '@omnara/react'
import type { ToolCall } from '@omnara/sdk'
import type { ReactNode } from 'react'
import * as z from 'zod'

import {
  describeReasoning,
  describeTool,
  summarizeActivity,
  type ToolInput as LabelInput,
  toolInputSchema,
  type ToolLabelSource,
  type ToolStatus,
} from '@/components/agents/toolLabels'
import { ChevronRight, CircleDashed } from '@/components/icons'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/collapsible'
import { useInfiniteQueryItems } from '@/hooks/use-infinite-query-items'
import { cn } from '@/lib/utils'

export type ToolPart = Extract<OmnaraUIMessage['parts'][number], { type: 'dynamic-tool' }>
export type ReasoningPart = Extract<OmnaraUIMessage['parts'][number], { type: 'reasoning' }>

// A finished call's output as the chat stream builds it: the result blocks.
const toolOutputSchema = z
  .object({ contentBlocks: z.array(z.object({ text: z.string().optional() })).optional() })
  .catch({})

function outcomeStatus(outcome: ToolPart['toolOutcome']): ToolStatus {
  switch (outcome) {
    case 'failed':
    case 'denied':
    case 'canceled':
      return outcome
    case 'succeeded':
    case undefined:
      return 'done'
  }
}

function labelSource(part: ToolPart, managedAssistant: boolean): ToolLabelSource {
  if (part.toolType === 'custom' && managedAssistant) return 'assistant'
  if (
    part.toolType === 'built_in' ||
    (part.toolType === undefined && part.state !== 'input-streaming')
  )
    return 'built_in'
  return 'other'
}

function toolStatus(part: ToolPart): ToolStatus {
  if (part.state === 'output-error') return 'failed'
  if (part.state !== 'output-available') return 'running'
  return outcomeStatus(part.toolOutcome)
}

function activityStep(part: ToolPart | ReasoningPart, managedAssistant: boolean) {
  if (part.type === 'reasoning') {
    return {
      part,
      kind: 'reasoning',
      status: part.state === 'streaming' ? 'running' : 'done',
    } as const
  }
  return {
    part,
    kind: 'tool',
    source: labelSource(part, managedAssistant),
    name: part.toolName,
    input: toolInputSchema.parse(part.input),
    status: toolStatus(part),
  } as const
}

/**
 * A run of consecutive tool calls, and the reasoning between them, as one plain-English line,
 * e.g. "Reasoned, ran 3 commands". It expands into a row per step; each row expands again to
 * show the reasoning, or what a call was given and what it returned.
 */
export function AgentToolGroup({
  parts,
  scope,
  managedAssistant,
}: {
  managedAssistant: boolean
  parts: (ToolPart | ReasoningPart)[]
  scope: AgentChatScope
}) {
  const steps = parts.map((part) => activityStep(part, managedAssistant))
  const running = steps.some((step) => step.status === 'running')
  const [only] = steps

  return (
    <Collapsible className="group/tools my-1.5 w-full max-w-3xl">
      <CollapsibleTrigger className="text-muted-foreground hover:text-foreground flex max-w-full items-center gap-1.5 text-left text-sm transition-colors">
        {running && <CircleDashed className="size-3.5 shrink-0 motion-safe:animate-spin" />}
        <span className="min-w-0 truncate">{summarizeActivity(steps)}</span>
        <ChevronRight
          aria-hidden="true"
          className="size-3.5 shrink-0 transition-transform group-data-[state=open]/tools:rotate-90"
        />
      </CollapsibleTrigger>
      <CollapsibleContent>
        {steps.length === 1 && only?.part.type === 'dynamic-tool' ? (
          <ToolDetails part={only.part} scope={scope} className="mt-2" />
        ) : steps.length === 1 && only?.part.type === 'reasoning' ? (
          <p className="text-muted-foreground mt-2 text-sm whitespace-pre-wrap">{only.part.text}</p>
        ) : (
          <div className="mt-2 divide-y overflow-hidden rounded-lg border">
            {steps.map((step) =>
              step.kind === 'reasoning' ? (
                <ReasoningRow key={step.part.id} part={step.part} status={step.status} />
              ) : (
                <ToolRow
                  key={step.part.id}
                  name={step.name}
                  input={step.input}
                  source={step.source}
                  status={step.status}
                >
                  <ToolDetails part={step.part} scope={scope} />
                </ToolRow>
              ),
            )}
          </div>
        )}
      </CollapsibleContent>
    </Collapsible>
  )
}

function ToolRow({
  name,
  input,
  status,
  source,
  children,
}: {
  name: string
  input: LabelInput
  status: ToolStatus
  source: ToolLabelSource
  children: ReactNode
}) {
  const { verb, target } = describeTool(name, input, status, source)
  return (
    <Collapsible className="group/tool">
      <CollapsibleTrigger className="hover:bg-muted/50 flex w-full items-center gap-1.5 px-3 py-2 text-left text-sm transition-colors">
        {status === 'running' && (
          <CircleDashed className="text-muted-foreground size-3.5 shrink-0 motion-safe:animate-spin" />
        )}
        <span
          className={cn(
            'min-w-0 truncate',
            status === 'failed' || status === 'denied'
              ? 'text-destructive'
              : 'text-muted-foreground',
          )}
        >
          {verb} <span className="text-foreground font-medium">{target}</span>
        </span>
        <ChevronRight
          aria-hidden="true"
          className="text-muted-foreground size-3.5 shrink-0 transition-transform group-data-[state=open]/tool:rotate-90"
        />
      </CollapsibleTrigger>
      <CollapsibleContent className="px-3 pb-3">{children}</CollapsibleContent>
    </Collapsible>
  )
}

function ReasoningRow({ part, status }: { part: ReasoningPart; status: ToolStatus }) {
  return (
    <Collapsible className="group/tool">
      <CollapsibleTrigger className="text-muted-foreground hover:bg-muted/50 flex w-full items-center gap-1.5 px-3 py-2 text-left text-sm transition-colors">
        {status === 'running' && (
          <CircleDashed className="size-3.5 shrink-0 motion-safe:animate-spin" />
        )}
        <span className="min-w-0 truncate">{describeReasoning(status)}</span>
        <ChevronRight
          aria-hidden="true"
          className="size-3.5 shrink-0 transition-transform group-data-[state=open]/tool:rotate-90"
        />
      </CollapsibleTrigger>
      <CollapsibleContent className="text-muted-foreground px-3 pb-3 text-sm whitespace-pre-wrap">
        {part.text}
      </CollapsibleContent>
    </Collapsible>
  )
}

/** What the call was given and what it returned, with text results shown as text. */
function ToolDetails({
  part,
  scope,
  className,
}: {
  part: ToolPart
  scope: AgentChatScope
  className?: string
}) {
  const result = part.state === 'output-available' ? resultText(part) : undefined
  return (
    <div className={cn('space-y-2', className)}>
      <ToolInput input={part.input ?? {}} />
      {part.toolType === 'built_in' && part.toolName === 'run_command' && (
        <ProgramToolCalls part={part} scope={scope} />
      )}
      {result !== undefined && (
        <pre className="text-muted-foreground type-code max-h-72 overflow-auto whitespace-pre-wrap">
          {result}
        </pre>
      )}
      {part.state === 'output-error' && (
        <p className="text-destructive text-xs">{part.errorText}</p>
      )}
    </div>
  )
}

function ToolInput({ input }: { input: unknown }) {
  return (
    <pre className="bg-muted/40 type-code max-h-72 overflow-auto rounded-md border p-3">
      {JSON.stringify(input, null, 2)}
    </pre>
  )
}

function resultText(part: ToolPart): string {
  const blocks = toolOutputSchema.parse(part.output).contentBlocks
  const texts = blocks?.map((block) => block.text) ?? []
  return blocks && texts.every((text) => text !== undefined)
    ? texts.join('\n')
    : JSON.stringify(part.output, null, 2)
}

function ProgramToolCalls({ part, scope }: { part: ToolPart; scope: AgentChatScope }) {
  const programCalls = useProgramToolCalls(scope, part.toolCallId)
  const calls = useInfiniteQueryItems(programCalls)
  if (calls.length === 0) return null
  return (
    <div className="space-y-1">
      <p className="text-muted-foreground text-xs font-medium">Tool calls from this command</p>
      <ul
        className="divide-y overflow-hidden rounded-lg border"
        aria-label="Tool calls from this command"
      >
        {calls.map((call) => (
          <li key={call.id}>
            <ToolRow
              source={call.type === 'built_in' ? 'built_in' : 'other'}
              name={call.name}
              input={toolInputSchema.parse(call.input)}
              status={programToolCallStatus(call)}
            >
              <ToolInput input={call.input} />
            </ToolRow>
          </li>
        ))}
      </ul>
      {programCalls.hasNextPage && (
        <button
          type="button"
          className="text-muted-foreground hover:text-foreground text-xs underline"
          disabled={programCalls.isFetchingNextPage}
          onClick={() => void programCalls.fetchNextPage()}
        >
          Show more tool calls
        </button>
      )}
    </div>
  )
}

function programToolCallStatus(call: ToolCall): ToolStatus {
  return call.state === 'completed' ? outcomeStatus(call.outcome) : 'running'
}
