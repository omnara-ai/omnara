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

export type ToolCallClaim =
  | { status: 'claimed'; sentSids: string[] }
  | { status: 'in_flight' }
  | { status: 'done'; result: SubmitToolCallResultRequest }

export type InteractionClaim = 'claimed' | 'in_flight' | 'presented'

/** Durable (or in-memory) delivery state keyed by tool-call ID and interaction ID. */
export interface DeliveryStore {
  claimToolCall(toolCallID: string): Promise<ToolCallClaim>
  recordToolCallProgress(toolCallID: string, sentSids: string[]): Promise<void>
  completeToolCall(toolCallID: string, result: SubmitToolCallResultRequest): Promise<void>
  releaseToolCall(toolCallID: string, sentSids: string[]): Promise<void>
  claimInteraction(interactionID: string): Promise<InteractionClaim>
  completeInteraction(interactionID: string, sid?: string): Promise<void>
  releaseInteraction(interactionID: string): Promise<void>
}

interface ToolCallRecord {
  status: 'in_flight' | 'done'
  leaseUntil?: number
  sentSids: string[]
  result?: SubmitToolCallResultRequest
}

interface InteractionRecord {
  status: 'in_flight' | 'presented'
  leaseUntil?: number
  sid?: string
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
        const sentSids = existing?.sentSids ? [...existing.sentSids] : []
        await storage.put(key, {
          status: 'in_flight',
          leaseUntil: timestamp + IN_FLIGHT_LEASE_MS,
          sentSids,
        } satisfies ToolCallRecord)
        return { status: 'claimed', sentSids }
      })
    },
    recordToolCallProgress(toolCallID, sentSids) {
      return serialized(async () => {
        const key = tcKey(toolCallID)
        const existing = await storage.get<ToolCallRecord>(key)
        if (existing?.status === 'done') return
        await storage.put(key, {
          status: 'in_flight',
          leaseUntil: now() + IN_FLIGHT_LEASE_MS,
          sentSids: [...sentSids],
        } satisfies ToolCallRecord)
      })
    },
    completeToolCall(toolCallID, result) {
      return serialized(async () => {
        const key = tcKey(toolCallID)
        const existing = await storage.get<ToolCallRecord>(key)
        await storage.put(key, {
          status: 'done',
          sentSids: existing?.sentSids ?? [],
          result,
        } satisfies ToolCallRecord)
      })
    },
    releaseToolCall(toolCallID, sentSids) {
      return serialized(async () => {
        const key = tcKey(toolCallID)
        const existing = await storage.get<ToolCallRecord>(key)
        if (existing?.status === 'done') return
        if (sentSids.length === 0) {
          await storage.delete(key)
          return
        }
        await storage.put(key, {
          status: 'in_flight',
          leaseUntil: 0,
          sentSids: [...sentSids],
        } satisfies ToolCallRecord)
      })
    },
    claimInteraction(interactionID) {
      return serialized(async () => {
        const key = intKey(interactionID)
        const existing = await storage.get<InteractionRecord>(key)
        if (existing?.status === 'presented') return 'presented'
        const timestamp = now()
        if (existing?.status === 'in_flight' && (existing.leaseUntil ?? 0) > timestamp) {
          return 'in_flight'
        }
        await storage.put(key, {
          status: 'in_flight',
          leaseUntil: timestamp + IN_FLIGHT_LEASE_MS,
        } satisfies InteractionRecord)
        return 'claimed'
      })
    },
    completeInteraction(interactionID, sid) {
      return serialized(async () => {
        await storage.put(intKey(interactionID), {
          status: 'presented',
          ...(sid ? { sid } : {}),
        } satisfies InteractionRecord)
      })
    },
    releaseInteraction(interactionID) {
      return serialized(async () => {
        const key = intKey(interactionID)
        const existing = await storage.get<InteractionRecord>(key)
        if (existing?.status === 'presented') return
        await storage.delete(key)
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
  | { op: 'recordToolCallProgress'; toolCallID: string; sentSids: string[] }
  | { op: 'completeToolCall'; toolCallID: string; result: SubmitToolCallResultRequest }
  | { op: 'releaseToolCall'; toolCallID: string; sentSids: string[] }
  | { op: 'claimInteraction'; interactionID: string }
  | { op: 'completeInteraction'; interactionID: string; sid?: string }
  | { op: 'releaseInteraction'; interactionID: string }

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
      case 'recordToolCallProgress':
        await this.store.recordToolCallProgress(body.toolCallID, body.sentSids)
        return Response.json({ ok: true })
      case 'completeToolCall':
        await this.store.completeToolCall(body.toolCallID, body.result)
        return Response.json({ ok: true })
      case 'releaseToolCall':
        await this.store.releaseToolCall(body.toolCallID, body.sentSids)
        return Response.json({ ok: true })
      case 'claimInteraction':
        return Response.json(await this.store.claimInteraction(body.interactionID))
      case 'completeInteraction':
        await this.store.completeInteraction(body.interactionID, body.sid)
        return Response.json({ ok: true })
      case 'releaseInteraction':
        await this.store.releaseInteraction(body.interactionID)
        return Response.json({ ok: true })
    }
  }
}

export function createDurableObjectDeliveryStore(
  namespace: DurableObjectNamespaceLike,
  agentID: string,
): DeliveryStore {
  const stub = namespace.get(namespace.idFromName(agentID))
  async function rpc<T>(payload: DeliveryStateRequest): Promise<T> {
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
    recordToolCallProgress: (toolCallID, sentSids) =>
      rpc<void>({ op: 'recordToolCallProgress', toolCallID, sentSids }),
    completeToolCall: (toolCallID, result) =>
      rpc<void>({ op: 'completeToolCall', toolCallID, result }),
    releaseToolCall: (toolCallID, sentSids) =>
      rpc<void>({ op: 'releaseToolCall', toolCallID, sentSids }),
    claimInteraction: (interactionID) =>
      rpc<InteractionClaim>({ op: 'claimInteraction', interactionID }),
    completeInteraction: (interactionID, sid) =>
      rpc<void>({ op: 'completeInteraction', interactionID, sid }),
    releaseInteraction: (interactionID) => rpc<void>({ op: 'releaseInteraction', interactionID }),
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

function isPermanentTwilioError(error: unknown): boolean {
  return (
    error instanceof TwilioError &&
    error.status >= 400 &&
    error.status < 500 &&
    error.status !== 429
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
  ): Promise<{ message: SendUserMessageInput; mediaContentType?: string }[]> {
    const requirements = new Map<
      string,
      { artifactID: string; richCardOnly: boolean; richCardFieldPath?: string }
    >()
    const recordArtifact = (ref: string | undefined, richCardOnly: boolean, fieldPath: string) => {
      if (!ref) return
      const artifactID = parseArtifactPath(ref)
      if (!artifactID) return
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

    if (requirements.size === 0) {
      return messages.map((message) => ({ message }))
    }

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
    const published = new Map<string, { url: string; contentType: string }>()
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
      await mediaBucket.put(key, response.body, {
        httpMetadata: { contentType },
      })
      published.set(req.artifactID, { url: `${baseURL}/${key}`, contentType })
    })

    const resolveRef = (ref: string) => {
      const artifactID = parseArtifactPath(ref)
      return artifactID ? published.get(artifactID)! : { url: ref, contentType: undefined }
    }

    return messages.map((message) => {
      if (message.kind === 'media' && message.media_url) {
        const resolved = resolveRef(message.media_url)
        return {
          message: { ...message, media_url: resolved.url },
          mediaContentType: resolved.contentType,
        }
      }
      if (message.kind === 'card' && message.card?.media_url) {
        const resolved = resolveRef(message.card.media_url)
        return {
          message: { ...message, card: { ...message.card, media_url: resolved.url } },
          mediaContentType: resolved.contentType,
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
  }

  const sendUserMessage: CustomToolHandler = async ({ toolCallID, input, signal }) => {
    const parsed = validateSendUserMessages(input)
    if (!parsed.ok) {
      return failed(
        `Nothing was sent. Fix these iOS RCS problems and call send_user_message again:\n- ${parsed.errors.join('\n- ')}`,
      )
    }

    const claim = await deliveryStore.claimToolCall(toolCallID)
    if (claim.status === 'done') return claim.result
    if (claim.status === 'in_flight') return { outcome: 'deferred' }

    const sentSids = [...claim.sentSids]
    let resolved: { message: SendUserMessageInput; mediaContentType?: string }[]
    try {
      resolved = await prepareOutboundMessages(parsed.value, signal)
    } catch (error) {
      if (signal.aborted) {
        await deliveryStore.releaseToolCall(toolCallID, sentSids)
        signal.throwIfAborted()
      }
      const result =
        sentSids.length === 0
          ? failed(`Could not prepare outbound media (${describeError(error)}). Nothing was delivered.`)
          : failed(
              `Sent ${sentSids.length} messages (${sentSids.join(', ')}) before preparing remaining media failed (${describeError(error)}).`,
            )
      await deliveryStore.completeToolCall(toolCallID, result)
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
        await deliveryStore.releaseToolCall(toolCallID, sentSids)
        signal.throwIfAborted()
      }
      const result =
        sentSids.length === 0
          ? failed(`Twilio could not prepare the message (${describeError(error)}). Nothing was delivered.`)
          : failed(
              `Sent ${sentSids.length} of ${plans.length} messages (${sentSids.join(', ')}) before Twilio could not prepare the remaining messages (${describeError(error)}).`,
            )
      await deliveryStore.completeToolCall(toolCallID, result)
      return result
    }

    const startOffset = sentSids.length
    for (let index = startOffset; index < plans.length; index++) {
      try {
        const sent = await twilio.sendPrepared(
          plans[index]!,
          target(signal),
          contentSids[index - startOffset],
        )
        sentSids.push(sent.sid ?? 'sent')
        if (index + 1 < plans.length) {
          await deliveryStore.recordToolCallProgress(toolCallID, sentSids)
        }
      } catch (error) {
        if (signal.aborted) {
          await deliveryStore.releaseToolCall(toolCallID, sentSids)
          signal.throwIfAborted()
        }
        console.error(`Twilio send failed for ${toolCallID} (${describeError(error)}).`)
        const result =
          sentSids.length === 0
            ? failed(`Twilio could not send the message (${describeError(error)}). Nothing was delivered.`)
            : failed(
                `Sent ${sentSids.length} of ${plans.length} messages (${sentSids.join(', ')}) before Twilio failed on message ${index + 1} (${describeError(error)}).`,
              )
        await deliveryStore.completeToolCall(toolCallID, result)
        return result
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
    await deliveryStore.completeToolCall(toolCallID, result)
    return result
  }

  const worker = createCustomToolWorker({
    client,
    path: { orgID: options.orgID, projectID: options.projectID },
    tools: { send_user_message: sendUserMessage },
  })

  async function* openInteractions(signal?: AbortSignal, omnaraClient: OmnaraClient = client) {
    let cursor: string | undefined
    do {
      signal?.throwIfAborted()
      const { data: page } = await sdk.listAgentInteractions({
        client: omnaraClient,
        path: agentPath,
        query: { state: 'open', cursor },
        signal,
        throwOnError: true,
      })
      yield* page.data
      cursor = page.next_cursor ?? undefined
    } while (cursor !== undefined)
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
    if (claim !== 'claimed') return false
    try {
      const sent = await twilio.sendRcsMessage(interactionToTwilioPlan(interaction), target(signal))
      await deliveryStore.completeInteraction(interaction.id, sent.sid)
      return true
    } catch (error) {
      if (isPermanentTwilioError(error)) {
        // Record permanently rejected interactions so cron and retries stop re-sending them.
        await deliveryStore.completeInteraction(interaction.id)
      } else {
        await deliveryStore.releaseInteraction(interaction.id)
      }
      throw error
    }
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
        if (isPermanentTwilioError(error)) {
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
  ) {
    await sdk.createAgentInput({
      client: inboundClient,
      path: agentPath,
      body: {
        content_blocks: contentBlocks,
        delivery_mode: 'steering',
        cancel_open_interactions: true,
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
    await submitSteering(contentBlocks, messageSid ? `twilio:${messageSid}` : undefined, signal)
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

  // Scoped to the one agent rather than worker.check(), which scans the whole project.
  // Recovers both ready send_user_message calls and any open interactions that missed webhook
  // presentation; deliveryStore prevents duplicate sends across retries and cron ticks.
  async function recover(signal?: AbortSignal) {
    let cursor: string | undefined
    do {
      signal?.throwIfAborted()
      const { data: page } = await sdk.listToolCalls({
        client,
        path: agentPath,
        query: { state: 'ready', type: 'custom', cursor },
        signal,
        throwOnError: true,
      })
      for (const call of page.data) {
        if (call.name !== 'send_user_message') continue
        try {
          await worker.handle(toUpdate(call), { signal })
        } catch (error) {
          console.error(`Recovery failed for ${call.id} (${describeError(error)}).`)
        }
      }
      cursor = page.next_cursor ?? undefined
    } while (cursor !== undefined)

    for await (const interaction of openInteractions(signal, client)) {
      try {
        await presentInteraction(interaction, signal ?? AbortSignal.timeout(4_500))
      } catch (error) {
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

function readDeliveryState(bindings: unknown): DurableObjectNamespaceLike | undefined {
  const ns = (bindings as { DELIVERY_STATE?: Partial<DurableObjectNamespaceLike> } | undefined)
    ?.DELIVERY_STATE
  return typeof ns?.idFromName === 'function' && typeof ns?.get === 'function'
    ? (ns as DurableObjectNamespaceLike)
    : undefined
}

type Runtime = ReturnType<typeof createPersonalAgentApp> & {
  key: string
  mediaBucket?: R2BucketLike
  deliveryState?: DurableObjectNamespaceLike
  recovering?: Promise<void>
}

let runtime: Runtime | undefined

function runtimeFor(bindings: unknown): Runtime {
  const env = readEnv(bindings)
  const mediaBucket = readMediaBucket(bindings)
  const deliveryState = readDeliveryState(bindings)
  const key = JSON.stringify([
    env.OMNARA_API_KEY,
    env.OMNARA_ORG_ID,
    env.OMNARA_PROJECT_ID,
    env.OMNARA_AGENT_ID,
    env.OMNARA_API_URL,
    env.OMNARA_WEBHOOK_SIGNING_SECRET,
    env.TWILIO_ACCOUNT_SID,
    env.TWILIO_AUTH_TOKEN,
    env.TWILIO_RCS_SENDER_ID,
    env.USER_PHONE_NUMBER,
    env.MEDIA_PUBLIC_BASE_URL,
    env.PUBLIC_BASE_URL,
  ])
  if (
    runtime?.key !== key ||
    runtime.mediaBucket !== mediaBucket ||
    runtime.deliveryState !== deliveryState
  ) {
    const agentID = env.OMNARA_AGENT_ID
    const deliveryStore =
      deliveryState && agentID
        ? createDurableObjectDeliveryStore(deliveryState, agentID)
        : undefined
    runtime = {
      ...createPersonalAgentAppFromEnv(env, { mediaBucket, deliveryStore }),
      key,
      mediaBucket,
      deliveryState,
    }
  }
  return runtime
}

export default {
  fetch(request: Request, bindings: unknown, ctx?: { waitUntil?: WaitUntil }) {
    return runtimeFor(bindings).app.fetch(request, bindings as Record<string, unknown>, ctx as never)
  },
  // Cloudflare Cron Triggers (wrangler.jsonc) call this once a minute.
  scheduled(_controller: unknown, bindings: unknown, ctx: { waitUntil: WaitUntil }) {
    const current = runtimeFor(bindings)
    if (current.recovering) return
    current.recovering = current
      .recover()
      .catch((error: unknown) => console.error(`Recovery check failed (${describeError(error)}).`))
      .finally(() => {
        current.recovering = undefined
      })
    ctx.waitUntil(current.recovering)
  },
}
