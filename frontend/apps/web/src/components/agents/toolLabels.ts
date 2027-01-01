// Plain-English descriptions of tool calls, e.g. "Read notes/todo.md" or "Ran 3 commands".
import * as z from 'zod'

export type ToolStatus = 'running' | 'done' | 'failed' | 'denied' | 'canceled'

// The input fields the descriptions read; a field of another shape counts as missing.
const field = z.string().optional().catch(undefined)
export const toolInputSchema = z
  .object({
    command: field,
    pattern: field,
    path: field,
    source: field,
    query: field,
    url: field,
    name: field,
    agent: field,
    target: field,
  })
  .catch({})
export type ToolInput = z.infer<typeof toolInputSchema>

/** [base, present participle, past] forms of the verb. */
type Verbs = [string, string, string]
export type ToolLabelSource = 'built_in' | 'assistant' | 'other'
interface ToolDef {
  source?: 'assistant'
  verbs: Verbs
  target: (input: ToolInput) => string
  /** [singular, plural] noun for counting repeated calls, e.g. "Ran 3 commands". */
  noun?: [string, string]
}

const list: Verbs = ['list', 'Listing', 'Listed']
const read: Verbs = ['read', 'Reading', 'Read']
const run: Verbs = ['run', 'Running', 'Ran']
const search: Verbs = ['search', 'Searching', 'Searched']
const stop: Verbs = ['stop', 'Stopping', 'Stopped']
const check: Verbs = ['check', 'Checking', 'Checked']

const str = (value: string | undefined) => value?.trim() ?? ''
/** Keeps long values, like a shell command, to one readable line. */
function short(value: string, max = 60) {
  let preview = ''
  let count = 0
  for (const character of value) {
    if (character === '\n' || count === max) return `${preview.trimEnd()}…`
    preview += character
    count++
  }
  return preview
}
const quoted = (value: string | undefined, fallback: string) =>
  str(value) ? `"${short(str(value))}"` : fallback
const pathOr = (value: string | undefined, fallback: string) =>
  str(value) ? short(str(value)) : fallback

function outlineName(value: string | undefined) {
  const target = str(value)
  if (/^e\d+$/.test(target)) return undefined
  const line = target.replace(/(?: \(off-screen\))?\s*\[e\d+\]$/, '')
  const text = /^(?:#+ |(?:row|notice|text|image): )(.+)$/.exec(line)?.[1]
  const name = /^(?:-- )?(?:[\w-]+ )?"([^"]+)"/.exec(line)?.[1]
  return text ?? name ?? (line === target ? value : undefined)
}

const files: [string, string] = ['file', 'files']

const toolDefs = {
  // Machines and processes
  run_command: {
    verbs: run,
    target: (i) => (str(i.command) ? short(str(i.command)) : 'a command'),
    noun: ['command', 'commands'],
  },
  write_process: {
    verbs: ['send', 'Sending', 'Sent'],
    target: () => 'input to a running command',
  },
  read_process: { verbs: read, target: () => 'output from a command', noun: ['output', 'outputs'] },
  stop_process: { verbs: stop, target: () => 'a running command' },
  watch_process: {
    verbs: ['watch', 'Watching', 'Watched'],
    target: (i) => (str(i.pattern) ? `a command for ${quoted(i.pattern, '')}` : 'a command'),
  },
  list_processes: { verbs: list, target: () => 'running commands' },
  create_machine: { verbs: ['create', 'Creating', 'Created'], target: () => 'a machine' },
  delete_machine: { verbs: ['delete', 'Deleting', 'Deleted'], target: () => 'a machine' },
  list_machines: { verbs: list, target: () => 'available machines' },
  inspect_machine: { verbs: check, target: () => 'a machine' },

  // Files stored in Omnara
  storage_list: {
    verbs: list,
    target: (i) => (str(i.pattern) ? `files matching ${short(str(i.pattern))}` : 'files'),
  },
  storage_read: { verbs: read, target: (i) => pathOr(i.path, 'a file'), noun: files },
  storage_search: {
    verbs: search,
    target: (i) => (str(i.path) ? `files in ${short(str(i.path))}` : 'files'),
  },
  storage_write: {
    verbs: ['write', 'Writing', 'Wrote'],
    target: (i) => pathOr(i.path, 'a file'),
    noun: files,
  },
  storage_upload: {
    verbs: ['save', 'Saving', 'Saved'],
    target: (i) => pathOr(i.source, 'a file from a machine'),
    noun: files,
  },
  storage_download: {
    verbs: ['copy', 'Copying', 'Copied'],
    target: (i) => `${pathOr(i.path, 'a file')} to a machine`,
    noun: files,
  },

  // Web
  web_search: {
    verbs: search,
    target: (i) => `the web for ${quoted(i.query, 'something')}`,
    noun: ['web search', 'web searches'],
  },
  web_fetch: {
    verbs: ['open', 'Opening', 'Opened'],
    target: (i) => pathOr(i.url, 'a page'),
    noun: ['page', 'pages'],
  },

  // People, skills, and other agents
  ask_question: { verbs: ['ask', 'Asking', 'Asked'], target: () => 'you a question' },
  get_current_time: { verbs: check, target: () => 'the current time' },
  create_scheduled_message: {
    verbs: ['schedule', 'Scheduling', 'Scheduled'],
    target: () => 'a message to itself',
    noun: ['scheduled message', 'scheduled messages'],
  },
  list_scheduled_messages: { verbs: list, target: () => 'its scheduled messages' },
  delete_scheduled_message: {
    verbs: ['delete', 'Deleting', 'Deleted'],
    target: () => 'a scheduled message',
  },
  skill: {
    verbs: ['load', 'Loading', 'Loaded'],
    target: (i) => (str(i.name) ? `the ${str(i.name)} skill` : 'a skill'),
  },
  spawn_agent: {
    verbs: ['start', 'Starting', 'Started'],
    target: (i) =>
      str(i.name) || str(i.agent) ? `the ${str(i.name) || str(i.agent)} subagent` : 'a subagent',
    noun: ['subagent', 'subagents'],
  },
  read_agent: { verbs: check, target: () => 'on an agent' },
  send_agent_message: { verbs: ['message', 'Messaging', 'Messaged'], target: () => 'an agent' },
  stop_agent: { verbs: stop, target: () => 'a subagent' },
  list_agents: { verbs: list, target: () => 'agents' },
  tool_search: { verbs: search, target: (i) => `tools for ${quoted(i.pattern, 'a pattern')}` },

  dashboard_click: {
    source: 'assistant',
    verbs: ['click', 'Clicking', 'Clicked'],
    target: (i) => quoted(outlineName(i.target), 'something on the page'),
  },
  dashboard_point_at: {
    source: 'assistant',
    verbs: ['point at', 'Pointing at', 'Pointed at'],
    target: (i) => quoted(outlineName(i.target), 'something on the page'),
  },
  dashboard_scroll: {
    source: 'assistant',
    verbs: ['scroll', 'Scrolling', 'Scrolled'],
    target: () => 'the page',
  },
} satisfies Record<string, ToolDef>
const tools = new Map<string, ToolDef>(Object.entries(toolDefs))

const humanize = (name: string) => name.replaceAll(/[_-]+/g, ' ').trim()

function toolDef(name: string, source: ToolLabelSource): ToolDef {
  const known = tools.get(name)
  if (known && (known.source ?? 'built_in') === source) return known
  // MCP tools arrive as mcp__{server}__{tool} and integration tools as
  // int__{integration}__{operation}; server and integration keys never contain underscores.
  const namespaced = /^(?:mcp|int)__([A-Za-z][A-Za-z0-9-]*)__(.+)$/.exec(name)
  if (namespaced?.[1] && namespaced[2]) {
    const tool = humanize(namespaced[2])
    const source = namespaced[1]
    return { verbs: ['use', 'Using', 'Used'], target: () => `${tool} on ${source}` }
  }
  return { verbs: ['use', 'Using', 'Used'], target: () => humanize(name) }
}

interface ToolDescription {
  /** The muted verb phrase, e.g. "Ran" or "Couldn't read". */
  verb: string
  /** The emphasized object of the verb, e.g. "npm test". */
  target: string
}

export function describeTool(
  name: string,
  input: ToolInput,
  status: ToolStatus,
  source: ToolLabelSource = 'built_in',
): ToolDescription {
  const { verbs, target } = toolDef(name, source)
  const [base, present, past] = verbs
  const verb = {
    running: present,
    done: past,
    failed: `Couldn't ${base}`,
    denied: `Wasn't allowed to ${base}`,
    // A canceled call may already have run part way, so don't claim it didn't happen.
    canceled: `Canceled ${present.toLowerCase()}`,
  }[status]
  return { verb, target: target(input) }
}

interface ToolCallItem {
  kind: 'tool'
  source?: ToolLabelSource
  name: string
  input: ToolInput
  status: ToolStatus
}
interface ReasoningItem {
  kind: 'reasoning'
  status: ToolStatus
}
/** One step of a run the chat collapses: a tool call or the model's reasoning between calls. */
type ActivityItem = ToolCallItem | ReasoningItem

export function describeReasoning(status: ToolStatus) {
  return status === 'running' ? 'Reasoning' : 'Reasoned'
}

/**
 * One line for a run of tool calls and reasoning. Repeated calls of a countable tool collapse
 * into a count ("Ran 3 commands") and reasoning reads once ("Reasoned"); the rest read as their
 * own phrase, up to three before "and N more".
 */
export function summarizeActivity(items: ActivityItem[]) {
  const thinking = items.some((item) => item.kind === 'reasoning' && item.status === 'running')
  const callCounts = new Map<string, number>()
  const countKey = (call: ToolCallItem) =>
    `${call.name}\u0000${call.status}\u0000${call.source ?? 'built_in'}`
  for (const item of items) {
    if (item.kind === 'tool')
      callCounts.set(countKey(item), (callCounts.get(countKey(item)) ?? 0) + 1)
  }
  // A Set keeps first-seen order and drops repeats, so each phrase reads once.
  const phrases = new Set<string>()
  for (const item of items) {
    if (item.kind === 'reasoning') {
      phrases.add(describeReasoning(thinking ? 'running' : 'done'))
      continue
    }
    const { noun } = toolDef(item.name, item.source ?? 'built_in')
    const count = callCounts.get(countKey(item)) ?? 1
    const { verb, target } = describeTool(item.name, item.input, item.status, item.source)
    phrases.add(noun && count > 1 ? `${verb} ${String(count)} ${noun[1]}` : `${verb} ${target}`)
  }
  const shown = [...phrases]
    .slice(0, 3)
    .map((phrase, index) =>
      index === 0 ? phrase : phrase.charAt(0).toLowerCase() + phrase.slice(1),
    )
  const more = phrases.size - shown.length
  return shown.join(', ') + (more > 0 ? ` and ${String(more)} more` : '')
}
