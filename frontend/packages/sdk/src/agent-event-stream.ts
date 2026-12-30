import * as z from 'zod'

import { forwardAbort } from './abort'
import type { OmnaraClient } from './client'
import { ApiError, type ApiErrorCode, zErrorResponse } from './errors'
import type {
  AgentEventStreamData,
  Error as ApiErrorBody,
  StreamEventsData,
} from './generated/types.gen'
import { zAgentSequence, zStreamEventsResponse } from './generated/zod.gen'
import { zJsonText } from './json-body'
import { abortableDelay, retryAfterMaximumDelayMs, retryDelay } from './retry'
import { createServerSentEventParser, type ServerSentEvent } from './server-sent-events'
import { relaxedSchema } from './validate-response'

export type AgentEventStreamFrame = Exclude<AgentEventStreamData, ApiErrorBody>
export type AgentEventStreamErrorKind = 'api' | 'client' | 'contract' | 'http' | 'transport'

export class AgentEventStreamError extends Error {
  readonly kind: AgentEventStreamErrorKind
  readonly status: number | undefined
  readonly code: ApiErrorCode | undefined
  readonly retryAfterMs: number | undefined

  constructor({
    kind,
    message,
    status,
    code,
    retryAfterMs,
    cause,
  }: {
    kind: AgentEventStreamErrorKind
    message: string
    status?: number
    code?: ApiErrorCode
    retryAfterMs?: number
    cause?: unknown
  }) {
    super(message, { cause })
    this.name = 'AgentEventStreamError'
    this.kind = kind
    this.status = status
    this.code = code
    this.retryAfterMs = retryAfterMs
  }
}

export type AgentEventStreamConnectionState =
  | { state: 'connected'; reconnected: boolean }
  | {
      state: 'reconnecting'
      attempt: number
      delayMs: number
      error: AgentEventStreamError
    }

export interface OpenAgentEventStreamOptions {
  client: OmnaraClient
  path: StreamEventsData['path']
  query?: StreamEventsData['query']
  headers?: StreamEventsData['headers']
  signal?: AbortSignal
  onConnectionStateChange?: (state: AgentEventStreamConnectionState) => void
}

const streamUrl: StreamEventsData['url'] =
  '/orgs/{orgID}/projects/{projectID}/agents/{agentID}/events/stream'
const stableConnectionResetMs = 10_000
// Must stay above the server heartbeat interval (agentEventStreamHeartbeatInterval in
// internal/httpapi/agent_runtime_routes.go); a quieter server would look stalled.
const stallTimeoutMs = 35_000

// event_kind stays open so kinds newer than this SDK still advance the cursor.
const zDurableCursor = z.object({
  event_kind: z.string(),
  sequence: zAgentSequence,
})
const relaxedStreamEvent = relaxedSchema(zStreamEventsResponse)
const zStreamFrame = zJsonText.pipe(relaxedStreamEvent)

function streamError(
  kind: AgentEventStreamErrorKind,
  message: string,
  options: { status?: number; code?: ApiErrorCode; retryAfterMs?: number; cause?: unknown } = {},
): AgentEventStreamError {
  return new AgentEventStreamError({ kind, message, ...options })
}

function retryable(error: AgentEventStreamError): boolean {
  if (error.kind === 'transport') return true
  if (error.kind === 'api') return error.code === 'service_unavailable'
  return (
    error.kind === 'http' &&
    (error.status === 408 || error.status === 429 || (error.status != null && error.status >= 500))
  )
}

type ConnectionEvent = { kind: 'connected' } | ServerSentEvent
type ConnectionOptions = Pick<OpenAgentEventStreamOptions, 'path' | 'query' | 'headers'>

async function settleWithin<T>(
  pending: Promise<T>,
  ms: number,
  attempt: AbortController,
): Promise<T> {
  let timer: ReturnType<typeof globalThis.setTimeout> | undefined
  const deadline = new Promise<never>((_, reject) => {
    timer = globalThis.setTimeout(() => {
      const error = streamError('transport', 'Agent event stream stalled')
      attempt.abort(error)
      reject(error)
    }, ms)
  })
  try {
    return await Promise.race([pending, deadline])
  } finally {
    globalThis.clearTimeout(timer)
  }
}

async function* openConnection(
  client: OmnaraClient,
  { path, query, headers }: ConnectionOptions,
  callerSignal: AbortSignal | undefined,
): AsyncGenerator<ConnectionEvent, never> {
  const attempt = new AbortController()
  const disposeCaller = forwardAbort(callerSignal, attempt)
  const { signal } = attempt
  let reader: ReadableStreamDefaultReader<Uint8Array> | undefined
  try {
    const dispatch = { started: false }
    const { error, response }: { error?: unknown; response?: Response } = await settleWithin(
      client.request({
        method: 'GET',
        url: streamUrl,
        path,
        query,
        headers: { Accept: 'text/event-stream', ...headers },
        parseAs: 'stream',
        responseStyle: 'fields',
        signal,
        throwOnError: false,
        fetch: (input, init) => {
          dispatch.started = true
          return (client.getConfig().fetch ?? globalThis.fetch)(input, init)
        },
      }),
      stallTimeoutMs,
      attempt,
    )
    if (response == null) {
      throw dispatch.started
        ? streamError('transport', 'Agent event stream disconnected', { cause: error })
        : streamError('client', 'Agent event stream request could not be prepared', {
            cause: error,
          })
    }
    if (response.status !== 200) {
      const apiError = await ApiError.fromResponse(response)
      await response.body?.cancel().catch(() => undefined)
      throw streamError('http', apiError.message, {
        status: response.status,
        code: apiError.code,
        retryAfterMs: apiError.retryAfterMs,
        cause: apiError,
      })
    }
    if (error !== undefined) {
      throw streamError('client', 'Agent event stream response was rejected', { cause: error })
    }
    const mediaType = response.headers.get('Content-Type')?.split(';', 1)[0]?.trim().toLowerCase()
    if (mediaType !== 'text/event-stream') {
      await response.body?.cancel().catch(() => undefined)
      throw streamError('contract', 'Agent event stream response is not text/event-stream')
    }
    if (response.body == null) {
      throw streamError('contract', 'Agent event stream response has no body')
    }
    reader = response.body.getReader()
    signal.throwIfAborted()
    yield { kind: 'connected' }
    const parser = createServerSentEventParser()
    const decoder = new TextDecoder()
    while (true) {
      signal.throwIfAborted()
      const chunk = await settleWithin(reader.read(), stallTimeoutMs, attempt)
      if (chunk.done) throw streamError('transport', 'Agent event stream ended unexpectedly')
      yield* parser.push(decoder.decode(chunk.value, { stream: true }))
    }
  } catch (error) {
    throw error instanceof AgentEventStreamError
      ? error
      : streamError('transport', 'Agent event stream disconnected', { cause: error })
  } finally {
    disposeCaller()
    await reader?.cancel().catch(() => undefined)
    reader?.releaseLock()
  }
}

function decodeFrame(text: string): AgentEventStreamData {
  const frame = zStreamFrame.safeParse(text)
  if (!frame.success) {
    throw streamError('contract', 'Agent event stream received data outside its API contract', {
      cause: frame.error,
    })
  }
  return frame.data
}

function isErrorFrame(data: AgentEventStreamData): data is ApiErrorBody {
  return zErrorResponse.safeParse(data).success
}

function durableSequence(data: AgentEventStreamData): number | undefined {
  const cursor = zDurableCursor.safeParse(data)
  return cursor.success ? cursor.data.sequence : undefined
}

export async function* openAgentEventStream({
  client,
  path,
  query,
  headers,
  signal,
  onConnectionStateChange,
}: OpenAgentEventStreamOptions): AsyncGenerator<AgentEventStreamFrame> {
  let cursor: number | undefined
  let consecutiveFailures = 0
  let hasRetried = false

  while (true) {
    let connectedAt: number | undefined
    let retryAfterMs: number | undefined
    try {
      const connection = openConnection(
        client,
        {
          path,
          query,
          headers: cursor == null ? headers : { ...headers, 'Last-Event-ID': cursor },
        },
        signal,
      )
      for await (const event of connection) {
        if (event.kind === 'connected') {
          connectedAt = Date.now()
          onConnectionStateChange?.({ state: 'connected', reconnected: hasRetried })
          continue
        }
        if (event.kind === 'retry') {
          retryAfterMs = event.delayMs
          continue
        }
        const data = decodeFrame(event.data)
        signal?.throwIfAborted()
        if (isErrorFrame(data)) {
          throw streamError('api', data.error, { code: data.code, retryAfterMs })
        }
        const sequence = durableSequence(data)
        if (sequence != null && cursor != null && sequence <= cursor) continue
        yield data
        consecutiveFailures = 0
        if (sequence != null) cursor = sequence
      }
    } catch (error) {
      if (signal?.aborted === true) return
      if (!(error instanceof AgentEventStreamError) || !retryable(error)) throw error
      if (connectedAt != null && Date.now() - connectedAt >= stableConnectionResetMs) {
        consecutiveFailures = 0
      }
      consecutiveFailures += 1
      const minimumMs = error.retryAfterMs ?? retryAfterMs ?? 0
      if (minimumMs > retryAfterMaximumDelayMs) {
        throw streamError(error.kind, error.message, {
          status: error.status,
          code: error.code,
          retryAfterMs: minimumMs,
          cause: error,
        })
      }
      const delayMs = retryDelay(consecutiveFailures, minimumMs)
      onConnectionStateChange?.({
        state: 'reconnecting',
        attempt: consecutiveFailures,
        delayMs,
        error,
      })
      hasRetried = true
      if (!(await abortableDelay(delayMs, signal))) return
    }
  }
}
