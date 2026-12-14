import {
  type AgentEvent,
  type AgentEventStreamConnectionState,
  type AgentInput,
  type OmnaraClient,
} from '@omnara/sdk'
import { type QueryClient, useQueryClient } from '@tanstack/react-query'
import { useEffect, useMemo, useSyncExternalStore } from 'react'

import { useOmnaraClient } from '../omnara-client'
import { projectActorsQueryPredicate } from './actors'
import { historyHasEvent, useAgentChatHistory } from './agent-chat-history'
import {
  eventsAfterSequence,
  hasToolCalls,
  isControlEvent,
  isTerminalEvent,
  type ModelOutputDelta,
  parseStreamData,
  projectAgentChat,
  sequenceNumber,
} from './agent-chat-messages'
import { ToolCallUpdates } from './agent-chat-tool-calls'
import {
  AgentChatRetry,
  createAgentChatInput,
  isDefiniteSendFailure,
  LocalChatSubmissions,
  sdkAgentChatTransport,
} from './agent-chat-transport'
import type {
  AgentChatData,
  AgentChatMessageInput,
  AgentChatOptions,
  AgentChatScope,
  AgentChatSessionOptions,
  AgentChatTransport,
  LocalAgentInput,
  UseAgentChatResult,
} from './agent-chat-types'
import {
  agentInputBacklogControls,
  agentInputBacklogQueryKey,
  cacheAgentInputBacklog,
  invalidateBacklogOnEvent,
  isScheduledBacklogInput,
  useAgentInputBacklog,
} from './agent-input-backlog'
import { invalidateSubagentList, openAgentInteractionsQueryKey } from './agent-interactions'
import { TraceInvalidationCoalescer } from './agent-traces'
import { invalidateBudgetQueries } from './budgets'
import { ToolCallQueryRefresher } from './program-tool-calls'
import { agentUsageQueryPredicate } from './usage'

export type { OmnaraUIMessage } from './agent-chat-messages'
export type {
  AgentChatAttachmentInput,
  AgentChatData,
  AgentChatHistoryStatus,
  AgentChatMessageInput,
  AgentChatOptions,
  AgentChatScope,
  AgentChatSessionOptions,
  AgentChatStatus,
  AgentChatTransport,
  OmnaraMessageMetadata,
  UseAgentChatResult,
} from './agent-chat-types'

const emptyBacklogInputs: AgentInput[] = []

export class AgentChatSession {
  private readonly client: OmnaraClient
  private readonly transport: AgentChatTransport
  private readonly scope: AgentChatScope
  private readonly queryClient: QueryClient
  private readonly inputReconciliationDelayMs: number
  private readonly traceInvalidator: TraceInvalidationCoalescer
  private readonly toolCallQueries: ToolCallQueryRefresher

  private listeners: (() => void)[] = []
  readonly toolCallUpdates = new ToolCallUpdates()
  private runController: AbortController | null = null

  private events: AgentEvent[] = []
  private deltas: ModelOutputDelta[] = []
  private completedCalls = new Set<string>()
  private cursor: number | undefined
  private localInputs = new Map<string, LocalAgentInput>()
  private readonly submissions = new LocalChatSubmissions()
  private readonly retry: AgentChatRetry
  private error: Error | undefined
  private errorSource: 'send' | 'stream' | undefined

  private data: AgentChatData = {
    events: [],
    deltas: [],
    localInputs: [],
    backlogInputs: [],
    error: undefined,
    streamError: undefined,
    hasOlderEvents: false,
  }

  constructor({
    client,
    queryClient,
    orgID,
    projectID,
    agentID,
    inputReconciliationDelayMs = 1000,
    traceInvalidationDelayMs = 250,
    retry = new AgentChatRetry(),
    transport = sdkAgentChatTransport,
  }: AgentChatSessionOptions) {
    this.client = client
    this.retry = retry
    this.transport = transport
    this.scope = { orgID, projectID, agentID }
    this.queryClient = queryClient
    this.inputReconciliationDelayMs = inputReconciliationDelayMs
    this.traceInvalidator = new TraceInvalidationCoalescer(
      queryClient,
      this.scope,
      traceInvalidationDelayMs,
    )
    this.toolCallQueries = new ToolCallQueryRefresher(queryClient, client, this.scope)
  }

  getData = (): AgentChatData => this.data

  subscribe = (listener: () => void): (() => void) => {
    this.listeners.push(listener)
    this.connect()
    return () => {
      this.listeners = this.listeners.filter((l) => l !== listener)
      if (this.listeners.length === 0) this.disconnect()
    }
  }

  start = (afterSequence: number): void => {
    if (this.cursor != null) return
    this.cursor = afterSequence
    this.connect()
  }

  sendMessage = async (
    message: AgentChatMessageInput,
    placement: LocalAgentInput['placement'] = 'conversation',
    getContext?: AgentChatOptions['getContext'],
  ): Promise<void> => {
    const text = message.text.trim()
    const attachments = message.attachments?.map((attachment) => ({ ...attachment })) ?? []
    if (text === '' && attachments.length === 0) {
      throw new Error('Agent messages must contain text or an attachment')
    }
    this.connect()
    const normalized = { text, attachments, attachmentCount: attachments.length }
    const attempt = this.retry.begin(this.scope, normalized)
    const { id } = attempt
    let context = attempt.context
    const confirmed = () => {
      if (this.localInputs.get(id)?.agentInputID != null) return true
      if (!attempt.confirmed() && !this.inputEchoLoaded(id)) return false
      this.clearLocalInput(id)
      return true
    }
    this.error = undefined
    this.errorSource = undefined
    this.localInputs.set(id, { id, ...normalized, placement })
    this.notify()
    await this.submissions.submit(id, placement, async () => {
      try {
        context ??=
          getContext == null
            ? []
            : (await getContext(id)).map((block) => ({
                ...block,
                metadata: { ...block.metadata, omnara_hidden: 'true' },
              }))
        const input = await createAgentChatInput(
          this.transport,
          this.client,
          this.scope,
          id,
          normalized,
          context,
        )
        this.acceptAgentInput(id, input)
      } catch (error) {
        if (confirmed()) return
        const sendError = error instanceof Error ? error : new Error('Could not send message')
        if (context != null && !isDefiniteSendFailure(sendError)) {
          void this.queryClient.invalidateQueries({
            queryKey: agentInputBacklogQueryKey(this.client, this.scope),
          })
          await new Promise((resolve) =>
            globalThis.setTimeout(resolve, this.inputReconciliationDelayMs),
          )
          if (confirmed()) return
          attempt.remember(context)
        }
        this.localInputs.delete(id)
        this.error = sendError
        this.errorSource = 'send'
        this.notify()
        throw error
      }
    })
  }

  private acceptAgentInput(id: string, input: AgentInput): void {
    if (this.inputEchoLoaded(id)) {
      this.clearLocalInput(id)
    } else {
      const localInput = this.localInputs.get(id)
      if (localInput != null) {
        const retainAttachments =
          input.state !== 'received' ||
          input.delivery_mode === 'immediate' ||
          localInput.placement === 'conversation'
        const attachments = retainAttachments ? localInput.attachments : undefined
        this.localInputs.set(id, { ...localInput, attachments, agentInputID: input.id })
        cacheAgentInputBacklog(this.queryClient, this.client, this.scope, input)
        void this.queryClient.invalidateQueries({
          queryKey: agentInputBacklogQueryKey(this.client, this.scope),
        })
        this.notify()
      }
    }
    void this.queryClient.invalidateQueries({
      predicate: projectActorsQueryPredicate(this.scope.orgID, this.scope.projectID),
    })
  }

  private clearLocalInput(id: string): void {
    if (!this.localInputs.delete(id)) return
    this.notify()
  }

  sentInput = this.submissions.sentInput
  localTurnInputKey = (events: AgentEvent[], isWorking: boolean) =>
    this.submissions.localTurnInputKey(events, this.events, isWorking)

  beginBacklogInputCancellation = (inputIDs: string[]): (() => void) => {
    const ids = new Set(inputIDs)
    const dismissed = [...this.localInputs].filter(([, input]) => ids.has(input.agentInputID ?? ''))
    dismissed.forEach(([id]) => this.localInputs.delete(id))
    if (dismissed.length > 0) this.notify()
    return () => {
      const restored = dismissed.filter(([, input]) => !this.inputEchoLoaded(input.id))
      restored.forEach(([id, input]) => this.localInputs.set(id, input))
      if (restored.length > 0) this.notify()
    }
  }

  private confirmSubmission(id: string | undefined): boolean {
    if (!this.retry.confirm(id)) return false
    if (this.errorSource === 'send') {
      this.error = undefined
      this.errorSource = undefined
    }
    return true
  }

  confirmBacklogInputs = (inputs: AgentInput[]): void => {
    let changed = false
    const byID = new Map<string, AgentInput>()
    const byKey = new Map<string, AgentInput>()
    for (const input of inputs) {
      byID.set(input.id, input)
      const key = input.input_idempotency_key
      if (key == null) continue
      byKey.set(key, input)
      if (this.confirmSubmission(key)) changed = true
    }
    for (const [id, localInput] of this.localInputs) {
      const backlogInput = byID.get(localInput.agentInputID ?? '') ?? byKey.get(id)
      if (backlogInput == null) continue
      if (localInput.agentInputID !== backlogInput.id) {
        const attachments = localInput.placement === 'backlog' ? undefined : localInput.attachments
        this.localInputs.set(id, { ...localInput, attachments, agentInputID: backlogInput.id })
        changed = true
      }
    }
    if (changed) this.notify()
  }

  private inputEchoLoaded(id: string): boolean {
    return this.hasLoadedEvent(
      (event) => event.event_kind === 'agent_input' && event.input_idempotency_key === id,
    )
  }

  private hasLoadedEvent(matches: (event: AgentEvent) => boolean): boolean {
    return this.events.some(matches) || historyHasEvent(this.queryClient, this.scope, matches)
  }

  private notify(): void {
    const localInputs = [...this.localInputs.values()]
    this.data = {
      events: this.events,
      deltas: this.deltas,
      localInputs,
      backlogInputs: [],
      error: this.error,
      streamError: this.errorSource === 'stream' ? this.error : undefined,
      hasOlderEvents: false,
    }
    for (const listener of this.listeners) listener()
  }

  private handleEvent(event: AgentEvent): void {
    const sequence = sequenceNumber(event.sequence)
    if (this.cursor == null || sequence <= this.cursor) return
    this.cursor = sequence
    this.events = [...this.events, event]
    this.clearStreamError()

    const inputIdempotencyKey =
      event.event_kind === 'agent_input' ? event.input_idempotency_key : undefined
    let localInputEcho = this.confirmSubmission(inputIdempotencyKey)
    if (event.event_kind === 'agent_input') {
      for (const [id, input] of this.localInputs) {
        if (id !== inputIdempotencyKey && input.agentInputID !== event.agent_input_id) continue
        this.localInputs.delete(id)
        localInputEcho = true
      }
    }
    if (localInputEcho) {
      void this.queryClient.invalidateQueries({
        predicate: projectActorsQueryPredicate(this.scope.orgID, this.scope.projectID),
      })
    }
    if (event.event_kind === 'model_output') {
      this.completedCalls.add(event.model_call_context_id)
      this.deltas = this.deltas.filter(
        (delta) => delta.model_call_context_id !== event.model_call_context_id,
      )
    }
    if (isTerminalEvent(event)) {
      this.deltas = this.deltas.filter((delta) => delta.turn_id !== event.turn_id)
      void this.queryClient.invalidateQueries({
        predicate: agentUsageQueryPredicate(this.scope.orgID, this.scope.projectID),
      })
      void invalidateBudgetQueries(this.queryClient, this.scope.orgID)
    }
    if (hasToolCalls(event) || event.event_kind === 'tool_result' || isControlEvent(event)) {
      this.invalidateInteractions()
    }
    if (event.event_kind === 'tool_result') this.toolCallUpdates.completed(event)
    const hasEvent = this.hasLoadedEvent.bind(this)
    invalidateBacklogOnEvent(this.queryClient, this.client, this.scope, event, hasEvent)
    void invalidateSubagentList(this.queryClient, this.client, this.scope, event, hasEvent)
    this.traceInvalidator.onEvent(event.turn_id, event.is_opening_event)
    this.notify()
  }

  private invalidateInteractions(): void {
    void this.queryClient.invalidateQueries({
      queryKey: openAgentInteractionsQueryKey(this.client, this.scope),
    })
  }

  private handleDelta(delta: ModelOutputDelta): void {
    if (this.completedCalls.has(delta.model_call_context_id)) return
    this.clearStreamError()
    if (delta.event.kind === 'error') {
      this.completedCalls.add(delta.model_call_context_id)
      this.deltas = this.deltas.filter(
        (candidate) => candidate.model_call_context_id !== delta.model_call_context_id,
      )
      this.notify()
      return
    }
    this.deltas = [...this.deltas, delta]
    this.notify()
  }

  private handleStreamError(message: string): void {
    this.error = new Error(message)
    this.errorSource = 'stream'
    this.notify()
  }

  private handleConnectionState(state: AgentEventStreamConnectionState): void {
    if (state.state === 'reconnecting') {
      this.deltas = []
      this.notify()
      return
    }
    if (state.reconnected) {
      this.traceInvalidator.onReconnect()
      this.toolCallQueries.refresh()
    }
  }

  disconnect = (): void => {
    this.runController?.abort()
    this.runController = null
    if (this.deltas.length > 0) {
      this.deltas = []
      this.notify()
    }
    this.traceInvalidator.cancel()
    this.toolCallQueries.cancel()
  }

  reconnect = (): void => {
    if (this.clearStreamError()) this.notify()
    this.connect()
  }

  private clearStreamError(): boolean {
    if (this.errorSource !== 'stream') return false
    this.error = undefined
    this.errorSource = undefined
    return true
  }

  private connect(): void {
    if (this.cursor == null || this.listeners.length === 0 || this.runController != null) return
    this.runController = new AbortController()
    void this.run(this.runController.signal)
  }

  private async run(signal: AbortSignal): Promise<void> {
    const cursor = this.cursor
    if (cursor == null) return
    try {
      const stream = this.transport.openAgentEventStream({
        client: this.client,
        path: this.scope,
        query: { after_sequence: cursor, stream_deltas: true },
        signal,
        onConnectionStateChange: (state) => {
          this.handleConnectionState(state)
        },
      })
      for await (const data of stream) {
        const parsed = parseStreamData(data)
        if (parsed.kind === 'delta') this.handleDelta(parsed.delta)
        else if (parsed.kind === 'event') this.handleEvent(parsed.event)
        else {
          this.toolCallQueries.refresh(parsed.update)
          this.toolCallUpdates.emit(parsed.update)
        }
      }
    } catch (error) {
      if (signal.aborted) return
      const message = error instanceof Error ? error.message : 'Agent event stream failed'
      this.handleStreamError(message)
      this.disconnect()
    }
  }
}

export function useAgentChat(
  scope: AgentChatScope,
  { getContext, retry }: AgentChatOptions = {},
): UseAgentChatResult {
  const client = useOmnaraClient()
  const queryClient = useQueryClient()
  const { orgID, projectID, agentID } = scope
  const inputBacklog = useAgentInputBacklog(scope)
  const history = useAgentChatHistory(client, scope)

  const newestLoadedSequence = sequenceNumber(history.data?.pages[0]?.data.at(-1)?.sequence)
  const session = useMemo(
    () => new AgentChatSession({ client, queryClient, orgID, projectID, agentID, retry }),
    [agentID, client, orgID, projectID, queryClient, retry],
  )
  useEffect(() => {
    if (history.status === 'success') session.start(newestLoadedSequence)
  }, [history.status, newestLoadedSequence, session])
  const sessionData = useSyncExternalStore(session.subscribe, session.getData, session.getData)
  const authoritativeBacklogInputs = inputBacklog.query.data?.data ?? emptyBacklogInputs
  useEffect(() => {
    session.confirmBacklogInputs(authoritativeBacklogInputs)
  }, [authoritativeBacklogInputs, session])
  const hasOlderEvents = history.status !== 'success' || history.hasNextPage
  const events = useMemo(
    () => [
      ...(history.data?.pages
        .slice()
        .reverse()
        .flatMap((page) => page.data) ?? []),
      ...eventsAfterSequence(sessionData.events, newestLoadedSequence),
    ],
    [history.data, newestLoadedSequence, sessionData.events],
  )
  const projected = useMemo(
    () =>
      projectAgentChat({
        ...sessionData,
        events,
        backlogInputs: authoritativeBacklogInputs,
        hasOlderEvents,
      }),
    [sessionData, events, authoritativeBacklogInputs, hasOlderEvents],
  )
  const inputPlacement =
    projected.isWorking ||
    projected.backlogInputs.some((input) => !isScheduledBacklogInput(input)) ||
    sessionData.localInputs.length > 0
      ? 'backlog'
      : 'conversation'

  return {
    events,
    messages: projected.messages,
    status: projected.status,
    isWorking: projected.isWorking,
    error: sessionData.error,
    streamError: sessionData.streamError,
    historyStatus: history.status,
    historyError: history.error,
    retryHistory: () => void history.refetch(),
    reconnect: session.reconnect,
    hasOlderMessages: history.hasNextPage,
    isLoadingOlderMessages: history.isFetchingNextPage,
    loadOlderMessages: () => void history.fetchNextPage(),
    sendMessage: (message) => session.sendMessage(message, inputPlacement, getContext),
    subscribeToolCallUpdates: session.toolCallUpdates.subscribe,
    sentInput: session.sentInput,
    localTurnInputKey: () => session.localTurnInputKey(events, projected.isWorking),
    inputBacklog: agentInputBacklogControls(
      inputBacklog,
      projected.backlogInputs,
      session.beginBacklogInputCancellation,
    ),
  }
}
