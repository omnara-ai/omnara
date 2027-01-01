/** @vitest-environment happy-dom */

import { OmnaraClientProvider, type OmnaraUIMessage, type UseAgentChatResult } from '@omnara/react'
import { createOmnaraClient } from '@omnara/sdk'
import { listAgentInteractionsQueryKey } from '@omnara/sdk/tanstack'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act } from 'react'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import { AgentConversation } from '@/components/agents/AgentConversation'
import { MessageScrollerProvider } from '@/components/ui/message-scroller'
import { ActiveOrgContext } from '@/lib/active-org-context'
import { currentUserOrg } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'

type Part = OmnaraUIMessage['parts'][number]
type ToolPart = Extract<Part, { type: 'dynamic-tool' }>

const activeOrg = currentUserOrg({ id: 'org' })
const scope = { orgID: 'org', projectID: 'project', agentID: 'agent' }
const load = vi.fn<typeof fetch>()
const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', fetch: load })
const interactionsKey = listAgentInteractionsQueryKey({
  path: scope,
  query: { state: 'open', limit: 100, include_subagents: true },
  client,
})
const question: OmnaraUIMessage = {
  id: 'question',
  role: 'user',
  parts: [{ type: 'text', id: 'question-text', text: 'Why did it fail?' }],
}
const text = (value: string): Part => ({ type: 'text', id: 'answer', text: value })
const reasoning = (state: 'streaming' | 'done'): Part => ({
  type: 'reasoning',
  id: 'reasoning',
  text: 'Weighing it up',
  state,
})
const command = (id: string, done: boolean): ToolPart => {
  const call = {
    type: 'dynamic-tool',
    id,
    toolCallId: id,
    toolName: 'run_command',
    toolType: 'built_in',
    input: { command: id },
  } as const
  return done
    ? {
        ...call,
        state: 'output-available',
        output: { contentBlocks: [] },
        toolOutcome: 'succeeded',
      }
    : { ...call, state: 'input-available' }
}
const answer = (parts: Part[]): OmnaraUIMessage => ({
  id: 'turn:current',
  role: 'assistant',
  parts,
})

const idle: UseAgentChatResult = {
  events: [],
  messages: [question],
  status: 'ready',
  isWorking: false,
  liveText: undefined,
  currentTurnMessage: undefined,
  error: undefined,
  streamError: undefined,
  historyStatus: 'success',
  historyError: null,
  retryHistory: vi.fn(),
  reconnect: vi.fn(),
  hasOlderMessages: false,
  isLoadingOlderMessages: false,
  loadOlderMessages: vi.fn(),
  sendMessage: vi.fn(),
  subscribeToolCallUpdates: () => () => undefined,
  inputBacklog: {
    inputs: [],
    actionPending: false,
    beginCancellation: vi.fn(),
    cancel: vi.fn(),
    promote: vi.fn(),
    move: vi.fn(),
  },
}
const working = (...parts: Part[]): UseAgentChatResult => {
  const currentTurnMessage = parts.length === 0 ? undefined : answer(parts)
  const last = parts.at(-1)
  return {
    ...idle,
    status: 'streaming',
    isWorking: true,
    liveText:
      last?.type === 'text' && last.text.trim() !== ''
        ? { key: last.text, finished: false }
        : undefined,
    messages: currentTurnMessage == null ? [question] : [question, currentTurnMessage],
    currentTurnMessage,
  }
}

const page = setupTestRoot()
let queryClient: QueryClient

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'setInterval', 'clearInterval'] })
  load.mockReset().mockReturnValue(new Promise(() => undefined))
  queryClient = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity } } })
  queryClient.setQueryData(['web-config'], {})
  queryClient.setQueryData(interactionsKey, { data: [], next_cursor: null })
})

afterEach(() => {
  queryClient.clear()
  vi.useRealTimers()
})

function show(chat: UseAgentChatResult) {
  act(() => {
    page.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={queryClient}>
          <ActiveOrgContext value={{ activeOrg, orgs: [activeOrg], setActiveOrgId: vi.fn() }}>
            <MessageScrollerProvider>
              <AgentConversation chat={chat} managedAssistant={false} {...scope} />
            </MessageScrollerProvider>
          </ActiveOrgContext>
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
  })
}

function wait(ms: number) {
  act(() => {
    vi.advanceTimersByTime(ms)
  })
}

function ribbonLines() {
  return [...page.container.querySelectorAll('[data-slot="working-ribbon"]')].map(
    (ribbon) => ribbon.parentElement?.textContent,
  )
}

const thinkingBlock: Part = { type: 'data-thinking', id: 'thinking', data: { active: true } }

it('shows one ribbon until the first answer text and keeps the existing labels', () => {
  show({ ...idle, status: 'submitted' })
  expect(ribbonLines()).toEqual(['Working'])
  show(working())
  expect(ribbonLines()).toEqual(['Working'])
  show(working(thinkingBlock))
  expect(ribbonLines()).toEqual(['Thinking…'])
  show(working(reasoning('streaming')))
  expect(ribbonLines()).toEqual(['Reasoning'])
  show(working(reasoning('done'), command('gh run list', false)))
  expect(ribbonLines()).toEqual(['Reasoned, running gh run list'])
  show(working(reasoning('done'), command('gh run list', true)))
  expect(ribbonLines()).toEqual(['Reasoned, ran gh run list'])
  show(working(reasoning('done'), command('gh run list', true), text('\n\n')))
  expect(ribbonLines()).toEqual(['Reasoned, ran gh run list'])
  show(working(reasoning('done'), command('gh run list', true), thinkingBlock))
  expect(ribbonLines()).toEqual(['Thinking…'])
  show(working(reasoning('done'), command('gh run list', true), text('The deploy')))
  expect(ribbonLines()).toEqual([])
  expect(page.container.textContent).toContain('Reasoned, ran gh run list')
})

it('returns only after answer text has been quiet for a second', () => {
  show(working(text('Let me')))
  wait(900)
  show(working(text('Let me check')))
  wait(900)
  expect(ribbonLines()).toEqual([])
  wait(100)
  expect(ribbonLines()).toEqual(['Working'])
  show(working(text('Let me check the logs')))
  expect(ribbonLines()).toEqual([])
  show(working(text('Let me check the logs'), command('npm test', false)))
  expect(ribbonLines()).toEqual(['Running npm test'])
})

it('stays hidden after the final answer while it is saved', () => {
  const paused = working(text('All done.'))
  show(paused)
  wait(1_000)
  expect(ribbonLines()).toEqual(['Working'])
  const finished = { ...paused, liveText: { key: 'answer', finished: true } }
  show(finished)
  wait(9_900)
  expect(ribbonLines()).toEqual([])
  wait(100)
  expect(ribbonLines()).toEqual(['Working'])
  show({ ...idle, messages: finished.messages })
  wait(20_000)
  expect(ribbonLines()).toEqual([])
})

it('stays when a thinking block closes without text', () => {
  const closed: Part = { type: 'data-thinking', id: 'thinking', data: { active: false } }
  show(working(text('Let me look'), closed))
  expect(ribbonLines()).toEqual(['Working'])
})

it('ignores answer text once it is saved, as the agent has moved on', () => {
  const chat = working(command('npm test', false), text('Checking the build.'))
  show(chat)
  expect(ribbonLines()).toEqual([])
  show({ ...chat, liveText: undefined })
  expect(ribbonLines()).toEqual(['Running npm test'])
})

it('hides when the live connection failed', () => {
  show({ ...working(), status: 'error', streamError: new Error('disconnected') })
  wait(5_000)
  expect(ribbonLines()).toEqual([])
})

it('stays on the header when the steps are expanded', () => {
  show(working(reasoning('done'), command('gh run list', true), command('npm test', false)))
  act(() => {
    page.container.querySelector('button')?.click()
  })
  expect(ribbonLines()).toEqual(['Reasoned, ran gh run list, running npm test'])
})

const setRequests = (...ids: string[]) => {
  act(() => {
    queryClient.setQueryData(interactionsKey, {
      data: ids.map((tool_call_id) => ({ tool_call_id })),
    })
  })
}

it('stays while another step is still running next to an open request', () => {
  setRequests('ask')
  show(working(command('npm test', false), command('ask', false)))
  expect(ribbonLines()).toHaveLength(1)
  show(working(command('npm test', true), command('ask', false)))
  expect(ribbonLines()).toEqual([])
})

it('ignores approvals opened from inside a command, which do not block the agent', () => {
  setRequests('call from a command')
  show(working(command('npm test', false)))
  expect(ribbonLines()).toHaveLength(1)
  show(working(command('npm test', true)))
  expect(ribbonLines()).toHaveLength(1)
  show(working(command('npm test', true), command('gh run list', false)))
  expect(ribbonLines()).toHaveLength(1)
})

it('waits for the first request check only when a step is unfinished', () => {
  queryClient.removeQueries({ queryKey: interactionsKey })
  show(working(command('ask', false)))
  expect(ribbonLines()).toEqual([])
  show(working())
  expect(ribbonLines()).toEqual(['Working'])
})

const leftover: ToolPart = {
  type: 'dynamic-tool',
  id: 'leftover',
  toolCallId: 'leftover',
  toolName: 'run_command',
  state: 'input-streaming',
  input: undefined,
}

it('hides for a saved question even when a failed reply left unsaved steps behind', () => {
  setRequests('ask')
  show(working(command('ask', false), leftover))
  expect(ribbonLines()).toEqual([])
})

it.each([[text('Checking the log.'), leftover], [thinkingBlock]])(
  'sits on the running step, not what a failed reply left behind',
  (...leftovers) => {
    show(working(command('npm test', false), ...leftovers))
    expect(ribbonLines()).toEqual(['Running npm test'])
  },
)

it('sits on the running step, not the open request after an attachment', () => {
  setRequests('ask')
  const attachment: Part = { type: 'data-media', id: 'media', data: { artifactId: 'artifact' } }
  show(working(command('npm test', false), attachment, command('ask', false)))
  expect(ribbonLines()).toEqual(['Running npm test'])
})

it('rechecks requests only while a step is running', async () => {
  show(working(command('npm test', true)))
  await act(() => vi.advanceTimersByTimeAsync(30_000))
  expect(load).not.toHaveBeenCalled()
  show(working(command('npm test', false)))
  await act(() => vi.advanceTimersByTimeAsync(30_000))
  expect(load).toHaveBeenCalledOnce()
})
