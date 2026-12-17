import {
  type AgentInteraction,
  type AgentInteractionUpdate,
  ApiError,
  bearerToken,
  type CreateAgentInputContentBlock,
  createCustomToolWorker,
  createOmnaraClient,
  CustomToolDeliveryError,
  type CustomToolHandler,
  type InlineMediaContentBlock,
  type OmnaraClient,
  sdk,
  type SubmitToolCallResultRequest,
  type ToolCall,
  verifyEventWebhook,
} from '@omnara/sdk'
import { type Context, Hono } from 'hono'
import { bodyLimit } from 'hono/body-limit'

import {
  interactionToTwilioPlan,
  isRichCardMedia,
  parseArtifactPath,
  parseInteractionButtonID,
  type SendUserMessageInput,
  toTwilioPlans,
  type TwilioSendPlan,
  validateSendUserMessages,
} from './rcs.js'
import {
  base64Encode,
  createTwilioClient,
  ensureRcsPrefix,
  normalizePhoneNumber,
  samePhoneNumber,
  type TwilioClient,
  TwilioError,
  verifyTwilioSignature,
} from './twilio.js'

const EMPTY_TWIML = '<?xml version="1.0" encoding="UTF-8"?><Response/>'
const MAX_INLINE_MEDIA_BYTES = 10 * 1024 * 1024
const MAX_COMBINED_INLINE_MEDIA_BYTES = 24 * 1024 * 1024
const MAX_OUTBOUND_ARTIFACTS = 10
const MAX_OUTBOUND_ARTIFACT_BYTES = 25 * 1024 * 1024
const MAX_COMBINED_OUTBOUND_ARTIFACT_BYTES = 50 * 1024 * 1024
const OUTBOUND_MEDIA_CONCURRENCY = 3
const IN_FLIGHT_LEASE_MS = 30_000
const RECOVERY_ITEM_TIMEOUT_MS = 10_000
const MAX_RECOVERY_TOOL_CALLS = 6
const MAX_RECOVERY_INTERACTIONS = 6
const MAX_RECOVERY_PAGES = 3
const MAX_MEMORY_STORE_ENTRIES = 1_000

type InlineMediaType = InlineMediaContentBlock['media_type']

const SUPPORTED_INLINE_MEDIA_TYPES = new Set<InlineMediaType>([
  'image/png',
  'image/jpeg',
  'image/gif',
  'image/webp',
  'audio/wav',
  'audio/mpeg',
  'audio/mp4',
  'audio/flac',
  'application/pdf',
  'text/plain',
  'text/markdown',
  'text/csv',
  'text/tab-separated-values',
  'text/x-iif',
  'application/msword',
  'application/rtf',
  'application/vnd.oasis.opendocument.text',
  'application/vnd.apple.pages',
  'application/vnd.apple.keynote',
  'application/vnd.apple.iwork',
  'application/vnd.ms-powerpoint',
  'application/vnd.ms-excel',
  'application/vnd.openxmlformats-officedocument.wordprocessingml.document',
  'application/vnd.openxmlformats-officedocument.presentationml.presentation',
  'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet',
])

const MIME_EXTENSIONS: Record<string, string> = {
  'image/png': 'png',
  'image/jpeg': 'jpg',
  'image/gif': 'gif',
  'image/webp': 'webp',
  'video/mp4': 'mp4',
  'video/webm': 'webm',
  'audio/mpeg': 'mp3',
  'audio/mp4': 'm4a',
  'audio/wav': 'wav',
  'audio/flac': 'flac',
  'application/pdf': 'pdf',
  'text/plain': 'txt',
  'text/markdown': 'md',
  'text/csv': 'csv',
}

/** The subset of a Cloudflare R2 bucket binding used to host outbound Omnara artifacts for RCS. */
export interface R2BucketLike {
  put(
    key: string,
    value: ReadableStream<Uint8Array> | ArrayBuffer | Uint8Array | string,
    options?: { httpMetadata?: { contentType?: string } },
  ): Promise<unknown>
}

export interface DurableObjectStorageLike {
  get<T = unknown>(key: string): Promise<T | undefined>
  put(key: string, value: unknown): Promise<void>
  delete(key: string): Promise<boolean | void>
}

export interface DurableObjectStateLike {
  storage: DurableObjectStorageLike
}

export interface DurableObjectNamespaceLike {
  idFromName(name: string): unknown
  get(id: unknown): { fetch(input: RequestInfo | URL, init?: RequestInit): Promise<Response> }
}

export interface PublishedArtifact {
  url: string
  contentType: string
}

export type ToolCallClaim =
  | {
      status: 'claimed'
      token: number
      sentSids: string[]
      publishedArtifacts: Record<string, PublishedArtifact>
    }
  | { status: 'in_flight' }
  | { status: 'done'; result: SubmitToolCallResultRequest }

export type InteractionClaim =
  | { status: 'claimed'; token: number }
  | { status: 'in_flight' }
  | { status: 'done' }

/** Durable (or in-memory) delivery state keyed by tool-call ID and interaction ID. */
export interface DeliveryStore {
  claimToolCall(toolCallID: string): Promise<ToolCallClaim>
  savePublishedArtifacts(
    toolCallID: string,
    token: number,
    publishedArtifacts: Record<string, PublishedArtifact>,
  ): Promise<boolean>
  markToolCallAttempted(toolCallID: string, token: number, index: number): Promise<boolean>
  recordToolCallProgress(toolCallID: string, token: number, sentSids: string[]): Promise<boolean>
  completeToolCall(
    toolCallID: string,
    token: number,
    result: SubmitToolCallResultRequest,
  ): Promise<boolean>
  releaseToolCall(toolCallID: string, token: number, sentSids: string[]): Promise<boolean>
  claimInteraction(interactionID: string): Promise<InteractionClaim>
  markInteractionAttempted(interactionID: string, token: number): Promise<boolean>
  completeInteraction(interactionID: string, token: number, sid?: string): Promise<boolean>
  rejectInteraction(interactionID: string, token: number): Promise<boolean>
  markInteractionUncertain(interactionID: string, token: number): Promise<boolean>
  releaseInteraction(interactionID: string, token: number): Promise<boolean>
}

interface ToolCallRecord {
  status: 'in_flight' | 'done'
  token: number
  leaseUntil?: number
  sentSids: string[]
  publishedArtifacts?: Record<string, PublishedArtifact>
  uncertainIndex?: number
  result?: SubmitToolCallResultRequest
}

interface InteractionRecord {
  status: 'in_flight' | 'presented' | 'rejected' | 'uncertain'
  token: number
  leaseUntil?: number
  sid?: string
  attempted?: boolean
}

function createStorageDeliveryStore(
  storage: DurableObjectStorageLike,
  now: () => number = Date.now,
): DeliveryStore {
  let queue: Promise<unknown> = Promise.resolve()
  function serialized<T>(work: () => Promise<T>): Promise<T> {
    const run = queue.then(work, work)
    queue = run.then(
      () => undefined,
      () => undefined,
    )
    return run
  }

  const tcKey = (id: string) => `tc:${id}`
  const intKey = (id: string) => `int:${id}`

  return {
    claimToolCall(toolCallID) {
      return serialized(async () => {
        const key = tcKey(toolCallID)
        const existing = await storage.get<ToolCallRecord>(key)
        if (existing?.status === 'done' && existing.result) {
          return { status: 'done', result: existing.result }
        }
        const timestamp = now()
        if (existing?.status === 'in_flight' && (existing.leaseUntil ?? 0) > timestamp) {
          return { status: 'in_flight' }
        }
        if (existing?.uncertainIndex !== undefined) {
          // A previous attempt started POSTing to Twilio and never confirmed non-delivery before
          // its lease expired; never blindly replay an attempted message.
          const sentSids = existing.sentSids ?? []
          const messageNum = existing.uncertainIndex + 1
          const result: SubmitToolCallResultRequest = failed(
            sentSids.length === 0
              ? `Twilio delivery outcome is uncertain for message ${messageNum}; the previous send attempt did not finish cleanly, so it was not automatically retried.`
              : `Sent ${sentSids.length} messages (${sentSids.join(', ')}) before message ${messageNum} had an uncertain Twilio outcome; the previous send attempt did not finish cleanly, so it was not automatically retried.`,
          )
          await storage.put(key, {
            status: 'done',
            token: existing.token,
            sentSids,
            publishedArtifacts: existing.publishedArtifacts,
            result,
          } satisfies ToolCallRecord)
          return { status: 'done', result }
        }
        const token = (existing?.token ?? 0) + 1
        const sentSids = existing?.sentSids ? [...existing.sentSids] : []
        const publishedArtifacts = existing?.publishedArtifacts
          ? { ...existing.publishedArtifacts }
          : {}
        await storage.put(key, {
          status: 'in_flight',
          token,
          leaseUntil: timestamp + IN_FLIGHT_LEASE_MS,
          sentSids,
          publishedArtifacts,
        } satisfies ToolCallRecord)
        return { status: 'claimed', token, sentSids, publishedArtifacts }
      })
    },
    savePublishedArtifacts(toolCallID, token, publishedArtifacts) {
      return serialized(async () => {
        const key = tcKey(toolCallID)
        const existing = await storage.get<ToolCallRecord>(key)
        if (existing?.status !== 'in_flight' || existing.token !== token) return false
        await storage.put(key, {
          ...existing,
          leaseUntil: now() + IN_FLIGHT_LEASE_MS,
          publishedArtifacts: { ...existing.publishedArtifacts, ...publishedArtifacts },
        } satisfies ToolCallRecord)
        return true
      })
    },
    markToolCallAttempted(toolCallID, token, index) {
      return serialized(async () => {
        const key = tcKey(toolCallID)
        const existing = await storage.get<ToolCallRecord>(key)
        if (existing?.status !== 'in_flight' || existing.token !== token) return false
        await storage.put(key, {
          ...existing,
          leaseUntil: now() + IN_FLIGHT_LEASE_MS,
          uncertainIndex: index,
        } satisfies ToolCallRecord)
        return true
      })
    },
    recordToolCallProgress(toolCallID, token, sentSids) {
      return serialized(async () => {
        const key = tcKey(toolCallID)
        const existing = await storage.get<ToolCallRecord>(key)
        if (existing?.status !== 'in_flight' || existing.token !== token) return false
        await storage.put(key, {
          status: 'in_flight',
          token,
          leaseUntil: now() + IN_FLIGHT_LEASE_MS,
          sentSids: [...sentSids],
          publishedArtifacts: existing.publishedArtifacts,
        } satisfies ToolCallRecord)
        return true
      })
    },
    completeToolCall(toolCallID, token, result) {
      return serialized(async () => {
        const key = tcKey(toolCallID)
        const existing = await storage.get<ToolCallRecord>(key)
        if (existing?.status !== 'in_flight' || existing.token !== token) return false
        await storage.put(key, {
          status: 'done',
          token,
          sentSids: existing.sentSids,
          publishedArtifacts: existing.publishedArtifacts,
          result,
        } satisfies ToolCallRecord)
        return true
      })
    },
    releaseToolCall(toolCallID, token, sentSids) {
      return serialized(async () => {
        const key = tcKey(toolCallID)
        const existing = await storage.get<ToolCallRecord>(key)
        if (existing?.status !== 'in_flight' || existing.token !== token) return false
        const hasArtifacts =
          existing.publishedArtifacts && Object.keys(existing.publishedArtifacts).length > 0
        if (sentSids.length === 0 && !hasArtifacts) {
          await storage.delete(key)
          return true
        }
        await storage.put(key, {
          status: 'in_flight',
          token,
          leaseUntil: 0,
          sentSids: [...sentSids],
          publishedArtifacts: existing.publishedArtifacts,
        } satisfies ToolCallRecord)
        return true
      })
    },
    claimInteraction(interactionID) {
      return serialized(async () => {
        const key = intKey(interactionID)
        const existing = await storage.get<InteractionRecord>(key)
        if (
          existing?.status === 'presented' ||
          existing?.status === 'rejected' ||
          existing?.status === 'uncertain'
        ) {
          return { status: 'done' }
        }
        const timestamp = now()
        if (existing?.status === 'in_flight' && (existing.leaseUntil ?? 0) > timestamp) {
          return { status: 'in_flight' }
        }
        if (existing?.attempted) {
          await storage.put(key, {
            status: 'uncertain',
            token: existing.token,
            attempted: true,
          } satisfies InteractionRecord)
          return { status: 'done' }
        }
        const token = (existing?.token ?? 0) + 1
        await storage.put(key, {
          status: 'in_flight',
          token,
          leaseUntil: timestamp + IN_FLIGHT_LEASE_MS,
        } satisfies InteractionRecord)
        return { status: 'claimed', token }
      })
    },
    markInteractionAttempted(interactionID, token) {
      return serialized(async () => {
        const key = intKey(interactionID)
        const existing = await storage.get<InteractionRecord>(key)
        if (existing?.status !== 'in_flight' || existing.token !== token) return false
        await storage.put(key, {
          ...existing,
          leaseUntil: now() + IN_FLIGHT_LEASE_MS,
          attempted: true,
        } satisfies InteractionRecord)
        return true
      })
    },
    completeInteraction(interactionID, token, sid) {
      return serialized(async () => {
        const key = intKey(interactionID)
        const existing = await storage.get<InteractionRecord>(key)
        if (existing?.status !== 'in_flight' || existing.token !== token) return false
        await storage.put(key, {
          status: 'presented',
          token,
          ...(sid ? { sid } : {}),
        } satisfies InteractionRecord)
        return true
      })
    },
    rejectInteraction(interactionID, token) {
      return serialized(async () => {
        const key = intKey(interactionID)
        const existing = await storage.get<InteractionRecord>(key)
        if (existing?.status !== 'in_flight' || existing.token !== token) return false
        await storage.put(key, {
          status: 'rejected',
          token,
        } satisfies InteractionRecord)
        return true
      })
    },
    markInteractionUncertain(interactionID, token) {
      return serialized(async () => {
        const key = intKey(interactionID)
        const existing = await storage.get<InteractionRecord>(key)
        if (existing?.status !== 'in_flight' || existing.token !== token) return false
        await storage.put(key, {
          status: 'uncertain',
          token,
          attempted: true,
        } satisfies InteractionRecord)
        return true
      })
    },
    releaseInteraction(interactionID, token) {
      return serialized(async () => {
        const key = intKey(interactionID)
        const existing = await storage.get<InteractionRecord>(key)
        if (existing?.status !== 'in_flight' || existing.token !== token) return false
        await storage.delete(key)
        return true
      })
    },
  }
}

export function createMemoryDeliveryStore(now: () => number = Date.now): DeliveryStore {
  const entries = new Map<string, unknown>()
  const storage: DurableObjectStorageLike = {
    async get<T = unknown>(key: string) {
      return entries.get(key) as T | undefined
    },
    async put(key: string, value: unknown) {
      entries.delete(key)
      entries.set(key, value)
      while (entries.size > MAX_MEMORY_STORE_ENTRIES) {
        const oldest = entries.keys().next().value
        if (oldest === undefined) break
        entries.delete(oldest)
      }
    },
    async delete(key: string) {
      return entries.delete(key)
    },
  }
  return createStorageDeliveryStore(storage, now)
}

type DeliveryStateRequest =
  | { op: 'claimToolCall'; toolCallID: string }
  | {
      op: 'savePublishedArtifacts'
      toolCallID: string
      token: number
      publishedArtifacts: Record<string, PublishedArtifact>
    }
  | { op: 'markToolCallAttempted'; toolCallID: string; token: number; index: number }
  | { op: 'recordToolCallProgress'; toolCallID: string; token: number; sentSids: string[] }
  | {
      op: 'completeToolCall'
      toolCallID: string
      token: number
      result: SubmitToolCallResultRequest
    }
  | { op: 'releaseToolCall'; toolCallID: string; token: number; sentSids: string[] }
  | { op: 'claimInteraction'; interactionID: string }
  | { op: 'markInteractionAttempted'; interactionID: string; token: number }
  | { op: 'completeInteraction'; interactionID: string; token: number; sid?: string }
  | { op: 'rejectInteraction'; interactionID: string; token: number }
  | { op: 'markInteractionUncertain'; interactionID: string; token: number }
  | { op: 'releaseInteraction'; interactionID: string; token: number }

/** Cloudflare Durable Object storing per-agent tool-call results and presented interaction IDs. */
export class DeliveryState {
  private readonly store: DeliveryStore

  constructor(state: DurableObjectStateLike) {
    this.store = createStorageDeliveryStore(state.storage)
  }

  async fetch(request: Request): Promise<Response> {
    if (request.method !== 'POST') return new Response('method not allowed', { status: 405 })
    const body = (await request.json()) as DeliveryStateRequest
    switch (body.op) {
      case 'claimToolCall':
        return Response.json(await this.store.claimToolCall(body.toolCallID))
      case 'savePublishedArtifacts':
        return Response.json(
          await this.store.savePublishedArtifacts(
            body.toolCallID,
            body.token,
            body.publishedArtifacts,
          ),
        )
      case 'markToolCallAttempted':
        return Response.json(
          await this.store.markToolCallAttempted(body.toolCallID, body.token, body.index),
        )
      case 'recordToolCallProgress':
        return Response.json(
          await this.store.recordToolCallProgress(body.toolCallID, body.token, body.sentSids),
        )
      case 'completeToolCall':
        return Response.json(
          await this.store.completeToolCall(body.toolCallID, body.token, body.result),
        )
      case 'releaseToolCall':
        return Response.json(
          await this.store.releaseToolCall(body.toolCallID, body.token, body.sentSids),
        )
      case 'claimInteraction':
        return Response.json(await this.store.claimInteraction(body.interactionID))
      case 'markInteractionAttempted':
        return Response.json(
          await this.store.markInteractionAttempted(body.interactionID, body.token),
        )
      case 'completeInteraction':
        return Response.json(
          await this.store.completeInteraction(body.interactionID, body.token, body.sid),
        )
      case 'rejectInteraction':
        return Response.json(await this.store.rejectInteraction(body.interactionID, body.token))
      case 'markInteractionUncertain':
        return Response.json(
          await this.store.markInteractionUncertain(body.interactionID, body.token),
        )
      case 'releaseInteraction':
        return Response.json(await this.store.releaseInteraction(body.interactionID, body.token))
    }
  }
}

export function createDurableObjectDeliveryStore(
  namespace: DurableObjectNamespaceLike,
  agentID: string,
): DeliveryStore {
  // Look up the stub per RPC call: Cloudflare Workers ties DO stubs to the active request.
  async function rpc<T>(payload: DeliveryStateRequest): Promise<T> {
    const stub = namespace.get(namespace.idFromName(agentID))
    const response = await stub.fetch('https://delivery-state/', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    })
    if (!response.ok) throw new Error(`DeliveryState HTTP ${response.status}`)
    return (await response.json()) as T
  }
  return {
    claimToolCall: (toolCallID) => rpc<ToolCallClaim>({ op: 'claimToolCall', toolCallID }),
    savePublishedArtifacts: (toolCallID, token, publishedArtifacts) =>
      rpc<boolean>({ op: 'savePublishedArtifacts', toolCallID, token, publishedArtifacts }),
    markToolCallAttempted: (toolCallID, token, index) =>
      rpc<boolean>({ op: 'markToolCallAttempted', toolCallID, token, index }),
    recordToolCallProgress: (toolCallID, token, sentSids) =>
      rpc<boolean>({ op: 'recordToolCallProgress', toolCallID, token, sentSids }),
    completeToolCall: (toolCallID, token, result) =>
      rpc<boolean>({ op: 'completeToolCall', toolCallID, token, result }),
    releaseToolCall: (toolCallID, token, sentSids) =>
      rpc<boolean>({ op: 'releaseToolCall', toolCallID, token, sentSids }),
    claimInteraction: (interactionID) =>
      rpc<InteractionClaim>({ op: 'claimInteraction', interactionID }),
    markInteractionAttempted: (interactionID, token) =>
      rpc<boolean>({ op: 'markInteractionAttempted', interactionID, token }),
    completeInteraction: (interactionID, token, sid) =>
      rpc<boolean>({ op: 'completeInteraction', interactionID, token, sid }),
    rejectInteraction: (interactionID, token) =>
      rpc<boolean>({ op: 'rejectInteraction', interactionID, token }),
    markInteractionUncertain: (interactionID, token) =>
      rpc<boolean>({ op: 'markInteractionUncertain', interactionID, token }),
    releaseInteraction: (interactionID, token) =>
      rpc<boolean>({ op: 'releaseInteraction', interactionID, token }),
  }
}

async function mapWithConcurrency<T, R>(
  items: readonly T[],
  concurrency: number,
  worker: (item: T, index: number) => Promise<R>,
): Promise<R[]> {
  const results = new Array<R>(items.length)
  let next = 0
  async function run() {
    while (next < items.length) {
      const index = next++
      results[index] = await worker(items[index]!, index)
    }
  }
  const workers = Array.from({ length: Math.min(concurrency, items.length) }, () => run())
  await Promise.all(workers)
  return results
}

async function readStreamWithCap(
  stream: ReadableStream<Uint8Array>,
  maxBytes: number,
): Promise<Uint8Array> {
  const reader = stream.getReader()
  const chunks: Uint8Array[] = []
  let total = 0
  try {
    while (true) {
      const { done, value } = await reader.read()
      if (done) break
      total += value.byteLength
      if (total > maxBytes) {
        throw new Error(`artifact exceeds ${maxBytes} bytes`)
      }
      chunks.push(value)
    }
  } catch (error) {
    await reader.cancel().catch(() => {})
    throw error
  }
  const bytes = new Uint8Array(total)
  let offset = 0
  for (const chunk of chunks) {
    bytes.set(chunk, offset)
    offset += chunk.byteLength
  }
  return bytes
}

type FixedLengthStreamCtor = new (
  expectedLength: number,
) => TransformStream<Uint8Array, Uint8Array>

async function uploadStreamToR2(
  bucket: R2BucketLike,
  key: string,
  stream: ReadableStream<Uint8Array>,
  contentType: string,
  expectedBytes: number | undefined,
  maxBytes: number,
  signal: AbortSignal,
): Promise<void> {
  const FixedLengthStreamImpl = (globalThis as { FixedLengthStream?: FixedLengthStreamCtor })
    .FixedLengthStream
  if (
    FixedLengthStreamImpl &&
    typeof expectedBytes === 'number' &&
    Number.isInteger(expectedBytes) &&
    expectedBytes >= 0 &&
    expectedBytes <= maxBytes
  ) {
    const fixed = new FixedLengthStreamImpl(expectedBytes)
    const [pipeOutcome, putOutcome] = await Promise.allSettled([
      stream.pipeTo(fixed.writable, { signal }),
      bucket.put(key, fixed.readable, { httpMetadata: { contentType } }),
    ])
    if (pipeOutcome.status === 'rejected') throw pipeOutcome.reason
    if (putOutcome.status === 'rejected') throw putOutcome.reason
    return
  }
  const bytes = await readStreamWithCap(stream, maxBytes)
  await bucket.put(key, bytes, { httpMetadata: { contentType } })
}

function normalizeInlineMediaType(raw: string | null | undefined): InlineMediaType | undefined {
  const normalized = raw?.split(';')[0]?.trim().toLowerCase()
  if (!normalized) return undefined
  const canonical = normalized === 'image/jpg' ? 'image/jpeg' : normalized
  return SUPPORTED_INLINE_MEDIA_TYPES.has(canonical as InlineMediaType)
    ? (canonical as InlineMediaType)
    : undefined
}

function extensionFor(filename: string | undefined, contentType: string): string {
  const fromName = filename ? /\.([a-z0-9]{1,8})$/i.exec(filename.trim())?.[1]?.toLowerCase() : ''
  if (fromName) return fromName
  return MIME_EXTENSIONS[contentType.split(';')[0]?.trim().toLowerCase() ?? ''] ?? ''
}

function describeError(error: unknown): string {
  const cause = error instanceof CustomToolDeliveryError ? error.cause : error
  if (cause instanceof ApiError) {
    return `HTTP ${cause.status}${cause.code ? ` (${cause.code})` : ''}`
  }
  if (cause instanceof TwilioError) return cause.message
  if (cause instanceof Error) return `${cause.name}: ${cause.message}`
  return 'unknown error'
}

/** Definite non-delivery rejections from Twilio (excludes 408 Request Timeout and 5xx). */
function isDefiniteTwilioRejection(error: unknown): boolean {
  return (
    error instanceof TwilioError &&
    error.status >= 400 &&
    error.status < 500 &&
    error.status !== 408
  )
}

/** Payload rejections from Twilio that will never succeed on retry (unlike 401/403/404/408). */
function isPermanentTwilioPayloadError(error: unknown): boolean {
  return error instanceof TwilioError && (error.status === 400 || error.status === 422)
}

/** Transient or fixable Twilio errors on interaction presentation that should be retried. */
function isRetryableInteractionTwilioError(error: unknown): boolean {
  return (
    error instanceof TwilioError &&
    [401, 403, 404, 408, 429, 502, 503, 504].includes(error.status)
  )
}

function isRetryableOmnaraError(error: unknown): boolean {
  if (error instanceof ApiError) {
    return error.status === 429 || error.status >= 500
  }
  return !(error instanceof Error && error.name === 'AbortError')
}

function delay(ms: number, signal: AbortSignal): Promise<void> {
  if (signal.aborted) return Promise.reject(signal.reason)
  return new Promise<void>((resolve, reject) => {
    const onAbort = () => {
      clearTimeout(timer)
      reject(signal.reason)
    }
    const timer = setTimeout(() => {
      signal.removeEventListener('abort', onAbort)
      resolve()
    }, ms)
    signal.addEventListener('abort', onAbort, { once: true })
  })
}

const failed = (text: string): SubmitToolCallResultRequest => ({
  outcome: 'failed',
  content_blocks: [{ type: 'text', text }],
})

/**
 * Count how many leading messages are guaranteed to have already been sent so resuming a partial
 * batch never re-fetches or re-uploads artifacts belonging to already-sent messages.
 */
function countAlreadySentMessages(
  messages: readonly SendUserMessageInput[],
  sentPlanCount: number,
  knownArtifacts: Record<string, PublishedArtifact>,
): number {
  let plansCovered = 0
  let count = 0
  for (const message of messages) {
    let messagePlans: number | undefined
    if (message.kind !== 'media' || (!message.text?.trim() && !message.actions?.length)) {
      messagePlans = 1
    } else if (message.media_url) {
      const artifactID = parseArtifactPath(message.media_url)
      if (!artifactID) {
        messagePlans = isRichCardMedia(message.media_url) ? 1 : 2
      } else if (knownArtifacts[artifactID]) {
        messagePlans = isRichCardMedia(
          knownArtifacts[artifactID].url,
          knownArtifacts[artifactID].contentType,
        )
          ? 1
          : 2
      }
    }
    if (messagePlans === undefined || plansCovered + messagePlans > sentPlanCount) break
    plansCovered += messagePlans
    count++
  }
  return count
}

export interface PersonalAgentOptions {
  client: OmnaraClient
  /** Optional Omnara client with retries enabled for inbound Twilio delivery (Twilio doesn't retry 500s). */
  inboundClient?: OmnaraClient
  orgID: string
  projectID: string
  /** The one agent whose tool calls, interactions, and inbound messages this receiver handles. */
  agentID: string
  signingSecret: string
  /** Attribute inbound messages to an external actor. Omnara rejects actors on user (PAT) requests. */
  attributeActor: boolean
  twilio: TwilioClient
  twilioAccountSid: string
  twilioAuthToken: string
  rcsSenderId: string
  userPhone: string
  /** Optional R2 bucket + public HTTPS base URL for hosting /artifacts/art_... outbound RCS media. */
  mediaBucket?: R2BucketLike
  mediaPublicBaseURL?: string
  /** Optional durable delivery store (Durable Object on Workers, in-memory map locally). */
  deliveryStore?: DeliveryStore
  /** Public origin Twilio calls, when a proxy rewrites the request URL used for signature checks. */
  publicBaseURL?: string
  /** Run best-effort background work (like typing indicators) without delaying HTTP responses. */
  waitUntil?: (promise: Promise<unknown>) => void
}

export function createPersonalAgentApp(options: PersonalAgentOptions) {
  const { client, twilio } = options
  const inboundClient = options.inboundClient ?? client
  const deliveryStore = options.deliveryStore ?? createMemoryDeliveryStore()
  const retryableToolErrors = new Map<string, unknown>()
  const agentPath = { orgID: options.orgID, projectID: options.projectID, agentID: options.agentID }
  const userPhone = normalizePhoneNumber(options.userPhone)
  const target = (signal?: AbortSignal) => ({
    to: userPhone,
    rcsSenderId: options.rcsSenderId,
    signal,
  })
  const actor = () =>
    options.attributeActor
      ? {
          actor: {
            provider_tenant_id: 'twilio:rcs',
            provider_user_id: userPhone,
            metadata: { source_label: 'Twilio RCS' },
          },
        }
      : {}

  async function bestEffortStoreWrite(label: string, work: () => Promise<unknown>) {
    try {
      await work()
    } catch (error) {
      console.warn(`Delivery state update failed (${label}: ${describeError(error)}).`)
    }
  }

  async function background(c: Context, work: () => Promise<void>) {
    const promise = work()
    if (options.waitUntil) {
      options.waitUntil(promise)
      return
    }
    try {
      c.executionCtx.waitUntil(promise)
      return
    } catch {
      await promise
    }
  }

  async function sendTyping(signal: AbortSignal) {
    try {
      await twilio.sendRcsTypingIndicator({
        rcsSenderId: options.rcsSenderId,
        userPhone,
        signal,
      })
    } catch (error) {
      console.warn(`Could not send the RCS typing indicator (${describeError(error)}).`)
    }
  }

  async function notifyUser(body: string, signal: AbortSignal) {
    try {
      await twilio.sendRcsMessage({ kind: 'message', body }, target(signal))
    } catch (error) {
      console.warn(`Could not send RCS delivery notice (${describeError(error)}).`)
    }
  }

  // Ask Omnara directly whether the agent is still running rather than keeping local typing state.
  // Twilio's RCS typing API only supports event: "START" (indicators expire after 20s or when a
  // reply arrives), so we simply stop sending START once Omnara reports idle or waiting.
  async function syncTyping(signal: AbortSignal) {
    try {
      const { data } = await sdk.getAgent({ client, path: agentPath, signal, throwOnError: true })
      if (data.agent.activity?.state === 'running') await sendTyping(signal)
    } catch (error) {
      console.warn(`Could not check agent activity for typing (${describeError(error)}).`)
    }
  }

  async function prepareOutboundMessages(
    messages: SendUserMessageInput[],
    signal: AbortSignal,
    optionsOverride: {
      knownArtifacts?: Record<string, PublishedArtifact>
      skipLeadingMessages?: number
    } = {},
  ): Promise<{
    resolved: { message: SendUserMessageInput; mediaContentType?: string }[]
    newlyPublished: Record<string, PublishedArtifact>
  }> {
    const knownArtifacts = optionsOverride.knownArtifacts ?? {}
    const skipLeading = optionsOverride.skipLeadingMessages ?? 0
    const requirements = new Map<
      string,
      { artifactID: string; richCardOnly: boolean; richCardFieldPath?: string }
    >()
    const recordArtifact = (ref: string | undefined, richCardOnly: boolean, fieldPath: string) => {
      if (!ref) return
      const artifactID = parseArtifactPath(ref)
      if (!artifactID || knownArtifacts[artifactID]) return
      const existing = requirements.get(artifactID)
      if (!existing) {
        requirements.set(artifactID, {
          artifactID,
          richCardOnly,
          ...(richCardOnly ? { richCardFieldPath: fieldPath } : {}),
        })
      } else if (richCardOnly && !existing.richCardOnly) {
        existing.richCardOnly = true
        existing.richCardFieldPath = fieldPath
      }
    }

    messages.forEach((message, index) => {
      if (index < skipLeading) return
      const prefix = messages.length > 1 ? `messages[${index}].` : ''
      if (message.kind === 'media') {
        recordArtifact(message.media_url, false, `${prefix}media_url`)
      } else if (message.kind === 'card') {
        recordArtifact(message.card?.media_url, true, `${prefix}card.media_url`)
      } else if (message.kind === 'carousel' && message.carousel) {
        message.carousel.cards.forEach((card, cardIndex) => {
          recordArtifact(card.media_url, true, `${prefix}carousel.cards[${cardIndex}].media_url`)
        })
      }
    })

    const newlyPublished: Record<string, PublishedArtifact> = {}
    if (requirements.size > 0) {
      const mediaBucket = options.mediaBucket
      const mediaPublicBaseURL = options.mediaPublicBaseURL
      if (!mediaBucket || !mediaPublicBaseURL) {
        throw new Error(
          'Cannot send /artifacts/... media because MEDIA_BUCKET and MEDIA_PUBLIC_BASE_URL are not configured; pass a public https:// URL instead.',
        )
      }
      if (requirements.size > MAX_OUTBOUND_ARTIFACTS) {
        throw new Error(
          `Too many unique /artifacts/... attachments in one send_user_message call (${requirements.size}; max ${MAX_OUTBOUND_ARTIFACTS}). Split them across separate calls or pass public https:// URLs.`,
        )
      }

      const reqList = [...requirements.values()]
      // Fetch and validate all metadata before downloading any artifact content.
      const metas = await mapWithConcurrency(reqList, OUTBOUND_MEDIA_CONCURRENCY, async (req) => {
        const { data: meta } = await sdk.getArtifact({
          client,
          path: { ...agentPath, artifactID: req.artifactID },
          signal,
          throwOnError: true,
        })
        return { req, meta }
      })

      let combinedBytes = 0
      for (const { req, meta } of metas) {
        const declaredType = meta.content_type || ''
        if (
          req.richCardOnly &&
          declaredType &&
          !isRichCardMedia(`https://x/${meta.filename ?? ''}`, declaredType)
        ) {
          throw new Error(
            `${req.richCardFieldPath ?? 'media_url'}: RCS cards and carousels only support image or video media (got ${declaredType}); use kind "media" for PDFs or audio`,
          )
        }
        const sizeBytes = meta.size_bytes ?? 0
        if (sizeBytes > MAX_OUTBOUND_ARTIFACT_BYTES) {
          throw new Error(
            `Artifact ${req.artifactID} exceeds the ${MAX_OUTBOUND_ARTIFACT_BYTES} byte limit (${sizeBytes} bytes).`,
          )
        }
        combinedBytes += sizeBytes
        if (combinedBytes > MAX_COMBINED_OUTBOUND_ARTIFACT_BYTES) {
          throw new Error(
            `Combined outbound /artifacts/... size exceeds the ${MAX_COMBINED_OUTBOUND_ARTIFACT_BYTES} byte limit.`,
          )
        }
      }

      const baseURL = mediaPublicBaseURL.replace(/\/+$/, '')
      await mapWithConcurrency(metas, OUTBOUND_MEDIA_CONCURRENCY, async ({ req, meta }) => {
        const { response } = await sdk.getArtifactContent({
          client,
          path: { ...agentPath, artifactID: req.artifactID },
          parseAs: 'stream',
          signal,
          throwOnError: true,
        })
        const contentType =
          meta.content_type ||
          response.headers.get('content-type')?.split(';')[0]?.trim() ||
          'application/octet-stream'
        if (
          req.richCardOnly &&
          !isRichCardMedia(`https://x/${meta.filename ?? ''}`, contentType)
        ) {
          await response.body?.cancel().catch(() => {})
          throw new Error(
            `${req.richCardFieldPath ?? 'media_url'}: RCS cards and carousels only support image or video media (got ${contentType}); use kind "media" for PDFs or audio`,
          )
        }
        if (!response.body) {
          throw new Error(`Artifact ${req.artifactID} returned an empty response body.`)
        }
        const ext = extensionFor(meta.filename, contentType)
        const key = `outbound/${req.artifactID}/${crypto.randomUUID()}${ext ? `.${ext}` : ''}`
        await uploadStreamToR2(
          mediaBucket,
          key,
          response.body,
          contentType,
          meta.size_bytes,
          MAX_OUTBOUND_ARTIFACT_BYTES,
          signal,
        )
        newlyPublished[req.artifactID] = { url: `${baseURL}/${key}`, contentType }
      })
    }

    const allPublished = { ...knownArtifacts, ...newlyPublished }
    const resolveRef = (ref: string) => {
      const artifactID = parseArtifactPath(ref)
      if (!artifactID) return { url: ref, contentType: undefined }
      const entry = allPublished[artifactID]
      return entry ? entry : { url: ref, contentType: undefined }
    }

    const resolved = messages.map((message, index) => {
      if (index < skipLeading) {
        if (message.kind === 'media' && message.media_url) {
          const entry = resolveRef(message.media_url)
          return {
            message: { ...message, media_url: entry.url },
            mediaContentType: entry.contentType,
          }
        }
        return { message }
      }
      if (message.kind === 'media' && message.media_url) {
        const entry = resolveRef(message.media_url)
        return {
          message: { ...message, media_url: entry.url },
          mediaContentType: entry.contentType,
        }
      }
      if (message.kind === 'card' && message.card?.media_url) {
        const entry = resolveRef(message.card.media_url)
        return {
          message: { ...message, card: { ...message.card, media_url: entry.url } },
          mediaContentType: entry.contentType,
        }
      }
      if (message.kind === 'carousel' && message.carousel) {
        return {
          message: {
            ...message,
            carousel: {
              cards: message.carousel.cards.map((card) => ({
                ...card,
                media_url: resolveRef(card.media_url).url,
              })),
            },
          },
        }
      }
      return { message }
    })

    return { resolved, newlyPublished }
  }

  const sendUserMessage: CustomToolHandler = async ({ toolCallID, input, signal }) => {
    const parsed = validateSendUserMessages(input)
    if (!parsed.ok) {
      return failed(
        `Nothing was sent. Fix these iOS RCS problems and call send_user_message again:\n- ${parsed.errors.join('\n- ')}`,
      )
    }

    let claim: ToolCallClaim
    try {
      claim = await deliveryStore.claimToolCall(toolCallID)
    } catch (error) {
      // Never let a DeliveryStore error reach createCustomToolWorker, which would submit a
      // permanent failed tool result. Defer and let /webhook return 500 for retry.
      retryableToolErrors.set(toolCallID, error)
      return { outcome: 'deferred' }
    }
    if (claim.status === 'done') return claim.result
    if (claim.status === 'in_flight') return { outcome: 'deferred' }

    const { token } = claim
    const sentSids = [...claim.sentSids]
    const skipLeadingMessages = countAlreadySentMessages(
      parsed.value,
      sentSids.length,
      claim.publishedArtifacts,
    )
    let resolved: { message: SendUserMessageInput; mediaContentType?: string }[]
    try {
      const prepared = await prepareOutboundMessages(parsed.value, signal, {
        knownArtifacts: claim.publishedArtifacts,
        skipLeadingMessages,
      })
      resolved = prepared.resolved
      if (Object.keys(prepared.newlyPublished).length > 0) {
        await bestEffortStoreWrite(`savePublishedArtifacts:${toolCallID}`, () =>
          deliveryStore.savePublishedArtifacts(toolCallID, token, prepared.newlyPublished),
        )
      }
    } catch (error) {
      if (signal.aborted) {
        await bestEffortStoreWrite(`releaseToolCall:${toolCallID}`, () =>
          deliveryStore.releaseToolCall(toolCallID, token, sentSids),
        )
        signal.throwIfAborted()
      }
      const result =
        sentSids.length === 0
          ? failed(`Could not prepare outbound media (${describeError(error)}). Nothing was delivered.`)
          : failed(
              `Sent ${sentSids.length} messages (${sentSids.join(', ')}) before preparing remaining media failed (${describeError(error)}).`,
            )
      await bestEffortStoreWrite(`completeToolCall:${toolCallID}`, () =>
        deliveryStore.completeToolCall(toolCallID, token, result),
      )
      return result
    }

    const plans = resolved.flatMap(({ message, mediaContentType }) =>
      toTwilioPlans(message, mediaContentType),
    )
    const remainingPlans = plans.slice(sentSids.length)
    let contentSids: (string | undefined)[]
    try {
      contentSids = await twilio.prepareContentSids(remainingPlans, signal)
    } catch (error) {
      if (signal.aborted) {
        await bestEffortStoreWrite(`releaseToolCall:${toolCallID}`, () =>
          deliveryStore.releaseToolCall(toolCallID, token, sentSids),
        )
        signal.throwIfAborted()
      }
      const result =
        sentSids.length === 0
          ? failed(`Twilio could not prepare the message (${describeError(error)}). Nothing was delivered.`)
          : failed(
              `Sent ${sentSids.length} of ${plans.length} messages (${sentSids.join(', ')}) before Twilio could not prepare the remaining messages (${describeError(error)}).`,
            )
      await bestEffortStoreWrite(`completeToolCall:${toolCallID}`, () =>
        deliveryStore.completeToolCall(toolCallID, token, result),
      )
      return result
    }

    const startOffset = sentSids.length
    for (let index = startOffset; index < plans.length; index++) {
      let marked: boolean
      try {
        marked = await deliveryStore.markToolCallAttempted(toolCallID, token, index)
      } catch (error) {
        if (sentSids.length === 0) {
          retryableToolErrors.set(toolCallID, error)
          return { outcome: 'deferred' }
        }
        console.error(
          `Delivery state unavailable before message ${index + 1} for ${toolCallID} (${describeError(error)}).`,
        )
        return failed(
          `Sent ${sentSids.length} of ${plans.length} messages (${sentSids.join(', ')}) before delivery state became unavailable prior to message ${index + 1}.`,
        )
      }
      if (!marked) return { outcome: 'deferred' }

      let sent: { sid?: string; contentSid?: string }
      try {
        sent = await twilio.sendPrepared(
          plans[index]!,
          target(signal),
          contentSids[index - startOffset],
        )
      } catch (error) {
        console.error(`Twilio send failed for ${toolCallID} (${describeError(error)}).`)
        const definiteRejection = isDefiniteTwilioRejection(error)
        const result = definiteRejection
          ? sentSids.length === 0
            ? failed(`Twilio rejected the message (${describeError(error)}). Nothing was delivered.`)
            : failed(
                `Sent ${sentSids.length} of ${plans.length} messages (${sentSids.join(', ')}) before Twilio rejected message ${index + 1} (${describeError(error)}).`,
              )
          : sentSids.length === 0
            ? failed(
                `Twilio delivery outcome is uncertain for message 1 (${describeError(error)}); the user may have received it, so it was not automatically retried.`,
              )
            : failed(
                `Sent ${sentSids.length} of ${plans.length} messages (${sentSids.join(', ')}) before message ${index + 1} had an uncertain Twilio outcome (${describeError(error)}); message ${index + 1} may have been delivered, so it was not automatically retried.`,
              )
        await bestEffortStoreWrite(`completeToolCall:${toolCallID}`, () =>
          deliveryStore.completeToolCall(toolCallID, token, result),
        )
        if (signal.aborted) signal.throwIfAborted()
        return result
      }

      sentSids.push(sent.sid ?? 'sent')
      if (index + 1 < plans.length) {
        await bestEffortStoreWrite(`recordToolCallProgress:${toolCallID}`, () =>
          deliveryStore.recordToolCallProgress(toolCallID, token, sentSids),
        )
      }
    }

    const sidSuffix = sentSids.length > 0 ? ` (${sentSids.join(', ')})` : ''
    const summary =
      plans.length === 1
        ? `Sent a ${resolved[0]!.message.kind} message to the user's phone${sidSuffix}.`
        : `Sent ${plans.length} messages in order to the user's phone${sidSuffix}.`
    const result: SubmitToolCallResultRequest = {
      outcome: 'succeeded',
      content_blocks: [{ type: 'text', text: summary }],
    }
    await bestEffortStoreWrite(`completeToolCall:${toolCallID}`, () =>
      deliveryStore.completeToolCall(toolCallID, token, result),
    )
    return result
  }

  const worker = createCustomToolWorker({
    client,
    path: { orgID: options.orgID, projectID: options.projectID },
    tools: { send_user_message: sendUserMessage },
  })

  async function* openInteractions(
    signal?: AbortSignal,
    omnaraClient: OmnaraClient = client,
    maxPages = Infinity,
  ) {
    let cursor: string | undefined
    let pages = 0
    do {
      signal?.throwIfAborted()
      const { data: page } = await sdk.listAgentInteractions({
        client: omnaraClient,
        path: agentPath,
        query: { state: 'open', cursor },
        signal,
        throwOnError: true,
      })
      pages++
      yield* page.data
      cursor = page.next_cursor ?? undefined
    } while (cursor !== undefined && pages < maxPages)
  }

  async function findOpenInteraction(
    id: string,
    signal?: AbortSignal,
    omnaraClient: OmnaraClient = client,
  ) {
    for await (const interaction of openInteractions(signal, omnaraClient))
      if (interaction.id === id) return interaction
    return undefined
  }

  async function presentInteraction(interaction: AgentInteraction, signal: AbortSignal) {
    const claim = await deliveryStore.claimInteraction(interaction.id)
    if (claim.status !== 'claimed') return false
    const { token } = claim
    const plan = interactionToTwilioPlan(interaction)

    let contentSid: string | undefined
    try {
      ;[contentSid] = await twilio.prepareContentSids([plan], signal)
    } catch (error) {
      if (isPermanentTwilioPayloadError(error)) {
        await bestEffortStoreWrite(`rejectInteraction:${interaction.id}`, () =>
          deliveryStore.rejectInteraction(interaction.id, token),
        )
      } else {
        await bestEffortStoreWrite(`releaseInteraction:${interaction.id}`, () =>
          deliveryStore.releaseInteraction(interaction.id, token),
        )
      }
      throw error
    }

    const marked = await deliveryStore.markInteractionAttempted(interaction.id, token)
    if (!marked) return false

    let sent: { sid?: string; contentSid?: string }
    try {
      sent = await twilio.sendPrepared(plan, target(signal), contentSid)
    } catch (error) {
      if (isPermanentTwilioPayloadError(error)) {
        await bestEffortStoreWrite(`rejectInteraction:${interaction.id}`, () =>
          deliveryStore.rejectInteraction(interaction.id, token),
        )
        throw error
      }
      if (isRetryableInteractionTwilioError(error)) {
        await bestEffortStoreWrite(`releaseInteraction:${interaction.id}`, () =>
          deliveryStore.releaseInteraction(interaction.id, token),
        )
        throw error
      }
      // Network reset, abort, or 500 during Messages.json: outcome is uncertain, so mark uncertain
      // rather than blindly re-sending duplicate cards (the user can still answer in Omnara).
      await bestEffortStoreWrite(`markInteractionUncertain:${interaction.id}`, () =>
        deliveryStore.markInteractionUncertain(interaction.id, token),
      )
      console.error(
        `Presenting interaction ${interaction.id} had an uncertain Twilio outcome; inspect it in the Omnara console (${describeError(error)}).`,
      )
      return false
    }

    await bestEffortStoreWrite(`completeInteraction:${interaction.id}`, () =>
      deliveryStore.completeInteraction(interaction.id, token, sent.sid),
    )
    return true
  }

  async function onInteractionUpdate(update: AgentInteractionUpdate, signal: AbortSignal) {
    if (update.state !== 'open') return false
    const interaction = await findOpenInteraction(update.id, signal)
    if (!interaction) return false
    return presentInteraction(interaction, signal)
  }

  const app = new Hono()
  app.post('/webhook', bodyLimit({ maxSize: 128 * 1024 }), async (c) => {
    let payload
    try {
      payload = await verifyEventWebhook({
        body: await c.req.text(),
        headers: c.req.raw.headers,
        signingSecret: options.signingSecret,
      })
    } catch {
      return c.text('invalid webhook', 400)
    }
    if (payload.data.agent_id !== options.agentID) {
      return c.body(null, 204)
    }
    const signal = AbortSignal.any([c.req.raw.signal, AbortSignal.timeout(4_500)])
    if (payload.event !== 'tool_call_update') {
      await background(c, () => syncTyping(AbortSignal.timeout(4_500)))
      return c.body(null, 204)
    }
    const interaction = payload.data.interaction_update
    if (interaction) {
      try {
        await onInteractionUpdate(interaction, signal)
      } catch (error) {
        if (isPermanentTwilioPayloadError(error)) {
          console.error(
            `Presenting interaction ${interaction.id} was rejected permanently by Twilio; answer it in the Omnara console (${describeError(error)}).`,
          )
        } else {
          console.error(
            `Presenting interaction ${interaction.id} failed; Omnara will redeliver the webhook (${describeError(error)}).`,
          )
          return c.text('interaction failed', 500)
        }
      }
    }
    try {
      await worker.handle(payload.data, { signal })
    } catch (error) {
      retryableToolErrors.delete(payload.data.tool_call_id)
      if (
        error instanceof CustomToolDeliveryError &&
        error.cause instanceof ApiError &&
        [400, 413, 422].includes(error.cause.status)
      ) {
        console.error(
          `Result rejected for ${error.call.toolCallID}; inspect the payload and submit a corrected or explicit failed result (${describeError(error)}).`,
        )
        return c.body(null, 204)
      }
      const callInfo =
        error instanceof CustomToolDeliveryError ? ` for ${error.call.toolCallID}` : ''
      console.error(
        `Custom tool processing failed${callInfo}; Omnara will redeliver the webhook (${describeError(error)}).`,
      )
      return c.text('tool call failed', 500)
    }
    const storeError = retryableToolErrors.get(payload.data.tool_call_id)
    if (storeError !== undefined) {
      retryableToolErrors.delete(payload.data.tool_call_id)
      console.error(
        `Delivery state failed for ${payload.data.tool_call_id}; Omnara will redeliver the webhook (${describeError(storeError)}).`,
      )
      return c.text('delivery state unavailable', 500)
    }
    const sentToUser =
      interaction?.state === 'open' ||
      (payload.data.state === 'ready' && payload.data.name === 'send_user_message')
    if (!sentToUser) await background(c, () => syncTyping(AbortSignal.timeout(4_500)))
    return c.body(null, 204)
  })

  function signatureURL(requestURL: string) {
    if (!options.publicBaseURL) return requestURL
    const url = new URL(requestURL)
    return `${options.publicBaseURL.replace(/\/+$/, '')}${url.pathname}${url.search}`
  }

  const twiml = (c: Context) => c.body(EMPTY_TWIML, 200, { 'Content-Type': 'text/xml' })

  async function submitSteering(
    contentBlocks: CreateAgentInputContentBlock[],
    idempotencyKey: string | undefined,
    signal: AbortSignal,
    cancelOpenInteractions = true,
  ) {
    await sdk.createAgentInput({
      client: inboundClient,
      path: agentPath,
      body: {
        content_blocks: contentBlocks,
        delivery_mode: 'steering',
        cancel_open_interactions: cancelOpenInteractions,
        ...actor(),
      },
      headers: idempotencyKey ? { 'Idempotency-Key': idempotencyKey } : undefined,
      signal,
      throwOnError: true,
    })
  }

  async function extractInboundMedia(
    params: URLSearchParams,
    signal: AbortSignal,
  ): Promise<{ mediaBlocks: InlineMediaContentBlock[]; notes: string[] }> {
    const mediaBlocks: InlineMediaContentBlock[] = []
    const notes: string[] = []
    const mediaCount = Math.min(Number(params.get('NumMedia') ?? 0) || 0, 20)
    let totalBytes = 0
    for (let index = 0; index < mediaCount; index++) {
      const url = params.get(`MediaUrl${index}`)
      if (!url) continue
      const declaredType = params.get(`MediaContentType${index}`)
      const precheckedType = declaredType ? normalizeInlineMediaType(declaredType) : undefined
      if (declaredType && !precheckedType) {
        notes.push(`Unsupported attachment (${declaredType}): ${url}`)
        continue
      }
      const remaining = MAX_COMBINED_INLINE_MEDIA_BYTES - totalBytes
      const cap = Math.min(MAX_INLINE_MEDIA_BYTES, remaining)
      if (cap <= 0) {
        notes.push(`Attachment skipped (24 MiB combined limit): ${url}`)
        continue
      }
      try {
        const downloaded = await twilio.fetchMedia(url, { maxBytes: cap, signal })
        const mediaType = precheckedType ?? normalizeInlineMediaType(downloaded.contentType)
        if (!mediaType) {
          notes.push(
            `Unsupported attachment (${downloaded.contentType || declaredType || 'unknown'}): ${url}`,
          )
          continue
        }
        totalBytes += downloaded.bytes.byteLength
        const ext = extensionFor(downloaded.filename, mediaType)
        mediaBlocks.push({
          type: 'media',
          media_type: mediaType,
          filename: downloaded.filename ?? `attachment-${index + 1}${ext ? `.${ext}` : ''}`,
          data: base64Encode(downloaded.bytes),
        })
      } catch (error) {
        signal.throwIfAborted()
        notes.push(`Attachment could not be downloaded (${describeError(error)}): ${url}`)
      }
    }
    return { mediaBlocks, notes }
  }

  /** Returns whether Omnara accepted something for the agent. */
  async function deliverInbound(params: URLSearchParams, signal: AbortSignal): Promise<boolean> {
    const messageSid = params.get('MessageSid') || undefined
    const tap = parseInteractionButtonID(params.get('ButtonPayload'))
    let tapNote: string | undefined
    if (tap) {
      const interaction = await findOpenInteraction(tap.interactionID, signal, inboundClient)
      // Keep interaction taps scoped to their target interaction so a late or retried tap never
      // falls through to steering with cancel_open_interactions: true and cancels a newer prompt.
      if (!interaction) return false
      const question = interaction.request.questions[tap.question]
      const option = question?.options[tap.option]
      if (interaction.request.questions.length === 1) {
        if (!option) return false
        if (option.allows_text && interaction.interaction_kind !== 'permission') {
          // The next text message answers it as steering, which cancels the open question.
          const prompt: TwilioSendPlan = {
            kind: 'message',
            body: `Reply with your answer for "${option.label}".`,
          }
          await twilio.sendRcsMessage(prompt, target(signal))
          return false
        }
        try {
          // @omnara/sdk does not auto-retry POST /resolve, so retry transient errors explicitly
          // (identical replays return 200 on Omnara, while conflicts return 409).
          for (let attempt = 0; attempt < 3; attempt++) {
            try {
              await sdk.resolveAgentInteraction({
                client: inboundClient,
                path: { ...agentPath, interactionID: interaction.id },
                body: { answers: [{ option_indices: [tap.option] }], ...actor() },
                signal,
                throwOnError: true,
              })
              break
            } catch (error) {
              if (attempt === 2 || signal.aborted || !isRetryableOmnaraError(error)) throw error
              await delay(150 * (attempt + 1), signal)
            }
          }
        } catch (error) {
          // 409 means the interaction was canceled or resolved differently; ignore without steering.
          if (error instanceof ApiError && error.status === 409) return false
          throw error
        }
        return true
      }
      const where = question
        ? `question ${tap.question + 1} ("${question.prompt}"), option ${tap.option + 1}${option ? ` ("${option.label}")` : ''}`
        : `question ${tap.question + 1}, option ${tap.option + 1}`
      tapNote = `The user tapped an answer to ${where} of your multi-question prompt "${interaction.request.title}".`
    }
    const { mediaBlocks, notes: mediaNotes } = await extractInboundMedia(params, signal)
    const text = inboundText(params, tapNote, mediaNotes)
    const contentBlocks: CreateAgentInputContentBlock[] = [
      ...(text ? [{ type: 'text' as const, text }] : []),
      ...mediaBlocks,
    ]
    if (contentBlocks.length === 0) return false
    // Never send cancel_open_interactions: true for an interaction button tap (e.g. multi-question),
    // so it cannot cancel an unrelated or newly opened prompt.
    await submitSteering(
      contentBlocks,
      messageSid ? `twilio:${messageSid}` : undefined,
      signal,
      !tap,
    )
    return true
  }

  app.post('/twilio/inbound', bodyLimit({ maxSize: 128 * 1024 }), async (c) => {
    const params = new URLSearchParams(await c.req.text())
    const valid = await verifyTwilioSignature({
      authToken: options.twilioAuthToken,
      signature: c.req.header('X-Twilio-Signature'),
      url: signatureURL(c.req.url),
      params,
    })
    if (!valid) {
      console.warn(
        `Rejected inbound Twilio webhook (${params.get('MessageSid') ?? 'no-sid'}): invalid signature.`,
      )
      return c.text('invalid signature', 403)
    }
    const inboundAccountSid = params.get('AccountSid')
    if (inboundAccountSid !== options.twilioAccountSid) {
      console.warn(
        `Rejected inbound Twilio webhook (${params.get('MessageSid') ?? 'no-sid'}): invalid AccountSid.`,
      )
      return c.text('invalid account', 403)
    }
    const expectedTo = ensureRcsPrefix(options.rcsSenderId).toLowerCase()
    if (params.get('To')?.trim().toLowerCase() !== expectedTo) {
      console.warn('Ignoring an inbound message not addressed to TWILIO_RCS_SENDER_ID.')
      return twiml(c)
    }
    const inboundFrom = params.get('From')
    if (!inboundFrom || !/^rcs:/i.test(inboundFrom) || !samePhoneNumber(inboundFrom, userPhone)) {
      console.warn('Ignoring an inbound message not sent over RCS from USER_PHONE_NUMBER.')
      return twiml(c)
    }
    const signal = AbortSignal.any([c.req.raw.signal, AbortSignal.timeout(10_000)])
    let accepted
    try {
      accepted = await deliverInbound(params, signal)
    } catch (error) {
      if (error instanceof ApiError && [400, 404, 409, 413, 422].includes(error.status)) {
        console.error(`Omnara rejected the inbound message (${describeError(error)}).`)
        const notice =
          error.status === 404
            ? 'Could not deliver your message: this agent is no longer active.'
            : error.status === 409
              ? 'Could not deliver your message right now because the agent queue is unavailable or full. Please try again shortly.'
              : 'Could not deliver your message to the agent.'
        await background(c, () => notifyUser(notice, AbortSignal.timeout(4_500)))
        return twiml(c)
      }
      console.error(`Could not deliver the inbound message to Omnara (${describeError(error)}).`)
      await background(c, () =>
        notifyUser(
          'Could not reach your agent right now. Please try sending your message again.',
          AbortSignal.timeout(4_500),
        ),
      )
      return c.text('delivery failed', 500)
    }
    // Only after Omnara accepted the input, so the user never sees "typing" for a lost message.
    if (accepted) await background(c, () => sendTyping(AbortSignal.timeout(4_500)))
    return twiml(c)
  })

  const toUpdate = (call: ToolCall) => ({
    org_id: options.orgID,
    project_id: options.projectID,
    tool_call_id: call.id,
    agent_id: call.agent_id,
    agent_profile_id: null,
    parent_agent_id: null,
    root_agent_id: call.agent_id,
    state: call.state,
    name: call.name,
    input: call.input,
  })

  const itemSignal = (parent?: AbortSignal) =>
    parent
      ? AbortSignal.any([parent, AbortSignal.timeout(RECOVERY_ITEM_TIMEOUT_MS)])
      : AbortSignal.timeout(RECOVERY_ITEM_TIMEOUT_MS)

  // Scoped to the one agent rather than worker.check(), which scans the whole project.
  // Recovers both ready send_user_message calls and open interactions within a per-invocation
  // subrequest budget, bounding each item well below IN_FLIGHT_LEASE_MS.
  async function recover(signal?: AbortSignal) {
    let cursor: string | undefined
    let callPages = 0
    let handledCalls = 0
    do {
      signal?.throwIfAborted()
      const { data: page } = await sdk.listToolCalls({
        client,
        path: agentPath,
        query: { state: 'ready', type: 'custom', cursor },
        signal,
        throwOnError: true,
      })
      callPages++
      for (const call of page.data) {
        if (handledCalls >= MAX_RECOVERY_TOOL_CALLS) break
        if (call.name !== 'send_user_message') continue
        handledCalls++
        try {
          await worker.handle(toUpdate(call), { signal: itemSignal(signal) })
        } catch (error) {
          console.error(`Recovery failed for ${call.id} (${describeError(error)}).`)
        }
        const storeError = retryableToolErrors.get(call.id)
        if (storeError !== undefined) {
          retryableToolErrors.delete(call.id)
          console.error(
            `Delivery state failed during recovery for ${call.id} (${describeError(storeError)}).`,
          )
        }
      }
      cursor = page.next_cursor ?? undefined
    } while (
      cursor !== undefined &&
      callPages < MAX_RECOVERY_PAGES &&
      handledCalls < MAX_RECOVERY_TOOL_CALLS
    )

    let handledInteractions = 0
    for await (const interaction of openInteractions(signal, client, MAX_RECOVERY_PAGES)) {
      if (handledInteractions >= MAX_RECOVERY_INTERACTIONS) break
      try {
        const presented = await presentInteraction(interaction, itemSignal(signal))
        if (presented) handledInteractions++
      } catch (error) {
        handledInteractions++
        console.error(
          `Recovery failed for interaction ${interaction.id} (${describeError(error)}).`,
        )
      }
    }
  }

  return { app, recover }
}

function findCoordinates(
  value: unknown,
  depth = 0,
): { latitude: number; longitude: number } | undefined {
  if (typeof value !== 'object' || value === null || depth > 4) return undefined
  const record = value as Record<string, unknown>
  const rawLat = record.latitude ?? record.Latitude
  const rawLng = record.longitude ?? record.Longitude
  if (rawLat !== undefined && rawLat !== null && rawLng !== undefined && rawLng !== null) {
    const latitude = Number(rawLat)
    const longitude = Number(rawLng)
    if (Number.isFinite(latitude) && Number.isFinite(longitude)) {
      return { latitude, longitude }
    }
  }
  for (const nested of Object.values(record)) {
    const found = findCoordinates(nested, depth + 1)
    if (found) return found
  }
  return undefined
}

/** Message text plus bracketed notes for button payloads, shared locations, and fallback attachment notes. */
export function inboundText(
  params: URLSearchParams,
  tapNote?: string,
  extraNotes: string[] = [],
): string {
  const notes: string[] = []
  const payload = params.get('ButtonPayload')
  const buttonText = params.get('ButtonText')
  if (payload)
    notes.push(`Tapped RCS button${buttonText ? ` "${buttonText}"` : ''} with payload: ${payload}`)
  if (tapNote) notes.push(tapNote)

  const interactive = params.get('InteractiveData')
  let location: { latitude: number; longitude: number } | undefined
  const latitude = Number(params.get('Latitude'))
  const longitude = Number(params.get('Longitude'))
  if (
    params.get('Latitude') &&
    params.get('Longitude') &&
    Number.isFinite(latitude) &&
    Number.isFinite(longitude)
  ) {
    location = { latitude, longitude }
  } else if (interactive) {
    try {
      location = findCoordinates(JSON.parse(interactive))
    } catch {}
  }
  if (location) {
    const address = params.get('Address') || params.get('Label')
    notes.push(
      `Shared location: ${location.latitude}, ${location.longitude}${address ? ` (${address})` : ''} https://maps.google.com/?q=${location.latitude},${location.longitude}`,
    )
  } else if (interactive) {
    notes.push(`Interactive data: ${interactive}`)
  }

  notes.push(...extraNotes)

  const body = params.get('Body')?.trim() ?? ''
  // A button tap's Body repeats its title; keep it so the agent sees what the user saw.
  return [body, ...notes.map((note) => `[${note}]`)].filter(Boolean).join('\n')
}

type Env = Record<string, string | undefined>
type WaitUntil = (promise: Promise<unknown>) => void

export function createPersonalAgentAppFromEnv(
  env: Env,
  extras: {
    mediaBucket?: R2BucketLike
    deliveryStore?: DeliveryStore
    waitUntil?: WaitUntil
  } = {},
) {
  function required(name: string) {
    const value = env[name]
    if (!value) throw new Error(`set ${name}`)
    return value
  }
  const apiKey = required('OMNARA_API_KEY')
  const rcsSenderId = required('TWILIO_RCS_SENDER_ID')
  const userPhone = normalizePhoneNumber(required('USER_PHONE_NUMBER'))
  if (!/^\+[1-9]\d{6,14}$/.test(userPhone))
    throw new Error('USER_PHONE_NUMBER must be E.164, like +14155550123')
  const accountSid = required('TWILIO_ACCOUNT_SID')
  const authToken = required('TWILIO_AUTH_TOKEN')
  const mediaPublicBaseURL = env.MEDIA_PUBLIC_BASE_URL || undefined
  if (mediaPublicBaseURL && !/^https:\/\//i.test(mediaPublicBaseURL)) {
    throw new Error('MEDIA_PUBLIC_BASE_URL must start with https://')
  }
  const baseUrl = env.OMNARA_API_URL || 'https://api.omnara.com/v1'
  return createPersonalAgentApp({
    client: createOmnaraClient({
      baseUrl,
      auth: bearerToken(apiKey),
      maxRetries: 0,
      timeoutMs: 4_500,
    }),
    inboundClient: createOmnaraClient({
      baseUrl,
      auth: bearerToken(apiKey),
      maxRetries: 3,
      timeoutMs: 10_000,
    }),
    orgID: required('OMNARA_ORG_ID'),
    projectID: required('OMNARA_PROJECT_ID'),
    agentID: required('OMNARA_AGENT_ID'),
    signingSecret: required('OMNARA_WEBHOOK_SIGNING_SECRET'),
    attributeActor: !apiKey.startsWith('omnara_pat_'),
    twilio: createTwilioClient({ accountSid, authToken }),
    twilioAccountSid: accountSid,
    twilioAuthToken: authToken,
    rcsSenderId,
    userPhone,
    mediaBucket: extras.mediaBucket,
    mediaPublicBaseURL,
    deliveryStore: extras.deliveryStore,
    publicBaseURL: env.PUBLIC_BASE_URL || undefined,
    waitUntil: extras.waitUntil,
  })
}

function readEnv(bindings: unknown): Env {
  const env: Env = {}
  const sources = [typeof process !== 'undefined' ? process.env : {}, bindings ?? {}]
  for (const source of sources) {
    for (const [name, value] of Object.entries(source as Record<string, unknown>)) {
      if (typeof value === 'string') env[name] = value
    }
  }
  return env
}

function readMediaBucket(bindings: unknown): R2BucketLike | undefined {
  const bucket = (bindings as { MEDIA_BUCKET?: Partial<R2BucketLike> } | undefined)?.MEDIA_BUCKET
  return typeof bucket?.put === 'function' ? (bucket as R2BucketLike) : undefined
}

function requireDeliveryState(bindings: unknown): DurableObjectNamespaceLike {
  const ns = (bindings as { DELIVERY_STATE?: Partial<DurableObjectNamespaceLike> } | undefined)
    ?.DELIVERY_STATE
  if (typeof ns?.idFromName !== 'function' || typeof ns?.get !== 'function') {
    throw new Error('bind DELIVERY_STATE Durable Object (see wrangler.jsonc)')
  }
  return ns as DurableObjectNamespaceLike
}

// Construct per-invocation on Cloudflare Workers so request-scoped bindings and Durable Object
// stubs are never reused across requests; DeliveryState owns cross-invocation coordination.
function createWorkerApp(bindings: unknown) {
  const env = readEnv(bindings)
  const agentID = env.OMNARA_AGENT_ID
  if (!agentID) throw new Error('set OMNARA_AGENT_ID')
  const deliveryState = requireDeliveryState(bindings)
  return createPersonalAgentAppFromEnv(env, {
    mediaBucket: readMediaBucket(bindings),
    deliveryStore: createDurableObjectDeliveryStore(deliveryState, agentID),
  })
}

export default {
  fetch(request: Request, bindings: unknown, ctx?: { waitUntil?: WaitUntil }) {
    return createWorkerApp(bindings).app.fetch(
      request,
      bindings as Record<string, unknown>,
      ctx as never,
    )
  },
  // Cloudflare Cron Triggers (wrangler.jsonc) call this once a minute.
  scheduled(_controller: unknown, bindings: unknown, ctx: { waitUntil: WaitUntil }) {
    ctx.waitUntil(
      createWorkerApp(bindings)
        .recover(AbortSignal.timeout(20_000))
        .catch((error: unknown) => console.error(`Recovery check failed (${describeError(error)}).`)),
    )
  },
}
