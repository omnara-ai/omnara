import {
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
  isSupportedRcsMediaType,
  MODEL_ACTION_ID_PREFIX,
  MODEL_BUTTON_ID_PREFIX,
  parseArtifactPath,
  parseInteractionButtonID,
  RCS_SUPPORTED_MEDIA_HINT,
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
const MAX_LINK_CARD_BYTES = 256 * 1024
const MAX_OUTBOUND_ARTIFACTS = 10
const MAX_OUTBOUND_ARTIFACT_BYTES = 16 * 1000 * 1000
const MAX_COMBINED_OUTBOUND_ARTIFACT_BYTES = 50 * 1000 * 1000
const OUTBOUND_MEDIA_CONCURRENCY = 3
const RECOVERY_ITEM_TIMEOUT_MS = 10_000
const RECOVERY_MIN_AGE_MS = 11 * 60_000
const MAX_RECOVERY_TOOL_CALLS = 6
const MAX_RECOVERY_PAGES = 3

const LINK_CARD_MEDIA_TYPES = new Set([
  'text/uri-list',
  'text/x-url',
  'application/x-url',
  'text/vcard',
  'text/x-vcard',
  'text/directory',
  'text/html',
  'application/xml',
  'text/xml',
  'application/x-plist',
  'application/json',
  'application/octet-stream',
])

const INTERNAL_MEDIA_HOSTS = new Set([
  'api.twilio.com',
  'media.twiliocdn.com',
  'storage.googleapis.com',
])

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
  // Cloudflare R2 requires a known-length stream (such as FixedLengthStream) when given a JS
  // ReadableStream; fall back to a size-capped buffer where FixedLengthStream is unavailable.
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
    const abort = new AbortController()
    const pipeSignal = AbortSignal.any([signal, abort.signal])
    const pipePromise = stream
      .pipeTo(fixed.writable, { signal: pipeSignal })
      .then(
        () => ({ ok: true as const }),
        (error: unknown) => ({ ok: false as const, error }),
      )
    let putError: unknown
    try {
      await bucket.put(key, fixed.readable, { httpMetadata: { contentType } })
    } catch (error) {
      putError = error
      abort.abort(error)
      await fixed.readable.cancel(error).catch(() => {})
    }
    const pipeOutcome = await pipePromise
    if (putError !== undefined) throw putError
    if (!pipeOutcome.ok) throw pipeOutcome.error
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

/** Payload rejections from Twilio that will never succeed on retry (unlike 401/403/404/408). */
function isPermanentTwilioPayloadError(error: unknown): boolean {
  return error instanceof TwilioError && (error.status === 400 || error.status === 422)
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
  /** Public origin Twilio calls, when a proxy rewrites the request URL used for signature checks. */
  publicBaseURL?: string
  /** Run best-effort background work (like typing indicators) without delaying HTTP responses. */
  waitUntil?: (promise: Promise<unknown>) => void
}

/**
 * Stateless personal-agent RCS receiver.
 *
 * Omnara's API is the source of truth for tool-call state, open interactions, and agent activity.
 * Delivery failures do not need durable state in the worker: webhook redelivery and periodic
 * recovery retries are sufficient for this single-user bridge.
 */
export function createPersonalAgentApp(options: PersonalAgentOptions) {
  const { client, twilio } = options
  const inboundClient = options.inboundClient ?? client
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
      const declaredType = meta.content_type || 'application/octet-stream'
      if (!isSupportedRcsMediaType(declaredType)) {
        throw new Error(
          `${req.richCardFieldPath ?? 'media_url'}: unsupported RCS media type "${declaredType}"; Twilio RCS only accepts ${RCS_SUPPORTED_MEDIA_HINT} — convert the file in your sandbox first`,
        )
      }
      if (
        req.richCardOnly &&
        !isRichCardMedia(`https://x/${meta.filename ?? ''}`, declaredType)
      ) {
        throw new Error(
          `${req.richCardFieldPath ?? 'media_url'}: RCS cards and carousels only support JPEG/PNG/GIF images or MP4/MPEG/WebM video (got ${declaredType}); use kind "media" for PDFs or audio`,
        )
      }
      const sizeBytes = meta.size_bytes ?? 0
      if (sizeBytes > MAX_OUTBOUND_ARTIFACT_BYTES) {
        throw new Error(
          `Artifact ${req.artifactID} exceeds Twilio RCS's 16 MB limit (${sizeBytes} bytes); compress or resize it in your sandbox first.`,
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
      if (!isSupportedRcsMediaType(contentType)) {
        await response.body?.cancel().catch(() => {})
        throw new Error(
          `${req.richCardFieldPath ?? 'media_url'}: unsupported RCS media type "${contentType}"; Twilio RCS only accepts ${RCS_SUPPORTED_MEDIA_HINT} — convert the file in your sandbox first`,
        )
      }
      if (
        req.richCardOnly &&
        !isRichCardMedia(`https://x/${meta.filename ?? ''}`, contentType)
      ) {
        await response.body?.cancel().catch(() => {})
        throw new Error(
          `${req.richCardFieldPath ?? 'media_url'}: RCS cards and carousels only support JPEG/PNG/GIF images or MP4/MPEG/WebM video (got ${contentType}); use kind "media" for PDFs or audio`,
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
      published.set(req.artifactID, { url: `${baseURL}/${key}`, contentType })
    })

    const resolveRef = (ref: string) => {
      const artifactID = parseArtifactPath(ref)
      return artifactID ? published.get(artifactID)! : { url: ref, contentType: undefined }
    }

    return messages.map((message) => {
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
  }

  // Stateless at-least-once delivery: Omnara's API is the source of truth for tool-call state,
  // and webhook retries / cron recovery handle transient failures without durable worker state.
  const sendUserMessage: CustomToolHandler = async ({ toolCallID, input, signal }) => {
    const parsed = validateSendUserMessages(input)
    if (!parsed.ok) {
      return failed(
        `Nothing was sent. Fix these iOS RCS problems and call send_user_message again:\n- ${parsed.errors.join('\n- ')}`,
      )
    }

    let resolved: { message: SendUserMessageInput; mediaContentType?: string }[]
    try {
      resolved = await prepareOutboundMessages(parsed.value, signal)
    } catch (error) {
      signal.throwIfAborted()
      return failed(
        `Could not prepare outbound media (${describeError(error)}). Nothing was delivered.`,
      )
    }

    const plans = resolved.flatMap(({ message, mediaContentType }) =>
      toTwilioPlans(message, mediaContentType),
    )
    let contentSids: (string | undefined)[]
    try {
      contentSids = await twilio.prepareContentSids(plans, signal)
    } catch (error) {
      signal.throwIfAborted()
      return failed(
        `Twilio could not prepare the message (${describeError(error)}). Nothing was delivered.`,
      )
    }

    // Await every Twilio send in order before returning the observed result to Omnara.
    const sentSids: string[] = []
    for (let index = 0; index < plans.length; index++) {
      try {
        const sent = await twilio.sendPrepared(plans[index]!, target(signal), contentSids[index])
        sentSids.push(sent.sid ?? 'sent')
      } catch (error) {
        signal.throwIfAborted()
        console.error(`Twilio send failed for ${toolCallID} (${describeError(error)}).`)
        return sentSids.length === 0
          ? failed(`Twilio could not send the message (${describeError(error)}). Nothing was delivered.`)
          : failed(
              `Sent ${sentSids.length} of ${plans.length} messages (${sentSids.join(', ')}) before Twilio failed on message ${index + 1} (${describeError(error)}).`,
            )
      }
    }

    const sidSuffix = sentSids.length > 0 ? ` (${sentSids.join(', ')})` : ''
    const summary =
      plans.length === 1
        ? `Sent a ${resolved[0]!.message.kind} message to the user's phone${sidSuffix}.`
        : `Sent ${plans.length} messages in order to the user's phone${sidSuffix}.`
    return {
      outcome: 'succeeded',
      content_blocks: [{ type: 'text', text: summary }],
    }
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

  async function onInteractionUpdate(update: AgentInteractionUpdate, signal: AbortSignal) {
    if (update.state !== 'open') return
    const interaction = await findOpenInteraction(update.id, signal)
    if (interaction) {
      await twilio.sendRcsMessage(interactionToTwilioPlan(interaction), target(signal))
    }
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
      const normalizedDeclared = declaredType?.split(';')[0]?.trim().toLowerCase() ?? ''
      const precheckedType = declaredType ? normalizeInlineMediaType(declaredType) : undefined
      const inspectAsLinkCard =
        !precheckedType && (!normalizedDeclared || LINK_CARD_MEDIA_TYPES.has(normalizedDeclared))
      if (declaredType && !precheckedType && !inspectAsLinkCard) {
        notes.push(`Unsupported attachment (${declaredType}): ${url}`)
        continue
      }
      const remaining = MAX_COMBINED_INLINE_MEDIA_BYTES - totalBytes
      const cap = Math.min(MAX_INLINE_MEDIA_BYTES, remaining)
      if (cap <= 0) {
        notes.push(`Attachment skipped (24 MiB combined limit): ${url}`)
        continue
      }
      const linkCardCap = Math.min(MAX_LINK_CARD_BYTES, cap)
      try {
        const downloaded = await twilio.fetchMedia(url, {
          // Choose the byte cap from the HTTP response's Content-Type so omitted or
          // application/octet-stream MediaContentType headers never clamp real photos/PDFs to 256 KiB.
          maxBytes: (responseType) =>
            precheckedType || normalizeInlineMediaType(responseType) ? cap : linkCardCap,
          signal,
        })
        const mediaType = precheckedType ?? normalizeInlineMediaType(downloaded.contentType)
        if (!mediaType) {
          const cardNotes = extractLinkCardNotes(
            downloaded.bytes,
            downloaded.contentType || normalizedDeclared,
            downloaded.filename,
          )
          if (cardNotes.length > 0) {
            notes.push(...cardNotes)
          } else {
            notes.push(
              `Unsupported attachment (${downloaded.contentType || declaredType || 'unknown'}): ${url}`,
            )
          }
          continue
        }
        if (mediaType === 'text/plain' && downloaded.bytes.byteLength <= MAX_LINK_CARD_BYTES) {
          const cardNotes = extractLinkCardNotes(downloaded.bytes, mediaType, downloaded.filename)
          if (cardNotes.length > 0) notes.push(...cardNotes)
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
        if (
          inspectAsLinkCard &&
          normalizedDeclared &&
          normalizedDeclared !== 'application/octet-stream' &&
          error instanceof Error &&
          error.message === `media exceeds ${linkCardCap} bytes`
        ) {
          notes.push(`Unsupported attachment (${declaredType}): ${url}`)
          continue
        }
        notes.push(`Attachment could not be downloaded (${describeError(error)}): ${url}`)
      }
    }
    return { mediaBlocks, notes }
  }

  /** Returns whether Omnara accepted something for the agent. */
  async function deliverInbound(params: URLSearchParams, signal: AbortSignal): Promise<boolean> {
    const messageSid = params.get('MessageSid') || undefined
    const rawPayload = params.get('ButtonPayload')
    const tap = parseInteractionButtonID(rawPayload)
    if (tap) {
      const interaction = await findOpenInteraction(tap.interactionID, signal, inboundClient)
      // Keep interaction taps scoped to their target interaction so a late, retried, or
      // non-resolvable tap never falls through to steering or cancels a newer prompt.
      if (!interaction || interaction.request.questions.length !== 1) return false
      const question = interaction.request.questions[tap.question]
      const option = question?.options[tap.option]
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
    // Tapping a link, map, or calendar button posts an ACTION webhook; ignore passive action taps
    // (anything without a shared location or media) so opening a link never starts a turn or
    // cancels an open approval.
    if (isPassiveActionTap(params)) return false

    const { mediaBlocks, notes: mediaNotes } = await extractInboundMedia(params, signal)
    const text = inboundText(params, undefined, mediaNotes)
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

  const itemSignal = (parent?: AbortSignal) =>
    parent
      ? AbortSignal.any([parent, AbortSignal.timeout(RECOVERY_ITEM_TIMEOUT_MS)])
      : AbortSignal.timeout(RECOVERY_ITEM_TIMEOUT_MS)

  // Scoped to the one agent rather than worker.check(), which scans the whole project.
  // Omnara's API is the source of truth: we intentionally stay stateless and rely on retries rather
  // than durable worker state. Only recovers ready custom tool calls (open interactions stay in
  // Omnara and are presented from interaction_update webhooks so the 1-minute cron never re-texts
  // unanswered questions).
  async function recover(signal?: AbortSignal) {
    let cursor: string | undefined
    let pages = 0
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
      pages++
      for (const call of page.data) {
        if (handledCalls >= MAX_RECOVERY_TOOL_CALLS) break
        if (call.name !== 'send_user_message') continue
        // Age-gate past Omnara's 10-minute webhook retry window so the 1-minute cron does not race
        // live webhook deliveries while keeping the worker completely stateless.
        const createdAtMs = Date.parse(call.created_at)
        if (Number.isFinite(createdAtMs) && Date.now() - createdAtMs < RECOVERY_MIN_AGE_MS) {
          continue
        }
        handledCalls++
        try {
          await worker.handle(toUpdate(call), { signal: itemSignal(signal) })
        } catch (error) {
          console.error(`Recovery failed for ${call.id} (${describeError(error)}).`)
        }
      }
      cursor = page.next_cursor ?? undefined
    } while (
      cursor !== undefined &&
      pages < MAX_RECOVERY_PAGES &&
      handledCalls < MAX_RECOVERY_TOOL_CALLS
    )
  }

  return { app, recover }
}

function parseJSON(raw: string | null): unknown {
  if (!raw) return undefined
  try {
    return JSON.parse(raw)
  } catch {
    return undefined
  }
}

function parseCoordinate(raw: unknown, min: number, max: number): number | undefined {
  if (typeof raw === 'string') {
    if (raw.trim() === '') return undefined
    const parsed = Number(raw)
    return Number.isFinite(parsed) && parsed >= min && parsed <= max ? parsed : undefined
  }
  if (typeof raw === 'number') {
    return Number.isFinite(raw) && raw >= min && raw <= max ? raw : undefined
  }
  return undefined
}

function findCoordinates(
  value: unknown,
  depth = 0,
): { latitude: number; longitude: number } | undefined {
  if (typeof value !== 'object' || value === null || depth > 6) return undefined
  const record = value as Record<string, unknown>
  const latitude = parseCoordinate(record.latitude ?? record.Latitude, -90, 90)
  const longitude = parseCoordinate(record.longitude ?? record.Longitude, -180, 180)
  if (latitude !== undefined && longitude !== undefined) {
    return { latitude, longitude }
  }
  for (const nested of Object.values(record)) {
    const found = findCoordinates(nested, depth + 1)
    if (found) return found
  }
  return undefined
}

function extractLocation(
  params: URLSearchParams,
  interactiveData: unknown,
  channelMetadata: unknown,
): { latitude: number; longitude: number } | undefined {
  const latitude = parseCoordinate(params.get('Latitude'), -90, 90)
  const longitude = parseCoordinate(params.get('Longitude'), -180, 180)
  if (latitude !== undefined && longitude !== undefined) {
    return { latitude, longitude }
  }
  return findCoordinates(interactiveData) ?? findCoordinates(channelMetadata)
}

function findButtonType(params: URLSearchParams, channelMetadata: unknown): string | undefined {
  const direct = params.get('ButtonType')?.trim().toUpperCase()
  if (direct) return direct
  const data = (channelMetadata as { data?: { context?: Record<string, unknown> } } | undefined)
    ?.data?.context
  const fromContext =
    typeof data?.buttonType === 'string'
      ? data.buttonType
      : typeof (data?.suggestionResponse as { type?: unknown } | undefined)?.type === 'string'
        ? ((data?.suggestionResponse as { type: string }).type)
        : undefined
  return fromContext?.trim().toUpperCase()
}

function isPassiveActionTap(params: URLSearchParams): boolean {
  const mediaCount = Number(params.get('NumMedia') ?? 0) || 0
  if (mediaCount > 0) return false
  const interactiveData = parseJSON(params.get('InteractiveData'))
  const channelMetadata = parseJSON(params.get('ChannelMetadata'))
  if (extractLocation(params, interactiveData, channelMetadata)) return false
  const payload = params.get('ButtonPayload')?.trim() ?? ''
  if (payload.startsWith(MODEL_ACTION_ID_PREFIX)) return true
  return findButtonType(params, channelMetadata) === 'ACTION'
}

function isUserLinkURL(raw: string): boolean {
  try {
    const parsed = new URL(raw)
    if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') return false
    const host = parsed.hostname.toLowerCase()
    if (!host || INTERNAL_MEDIA_HOSTS.has(host) || host.endsWith('.rbm.goog')) return false
    return true
  } catch {
    return false
  }
}

function cleanURL(raw: string): string | undefined {
  let trimmed = raw
  while (trimmed.length > 0) {
    const last = trimmed[trimmed.length - 1]
    if (last === '.' || last === ',' || last === ';' || last === '!' || last === '?') {
      trimmed = trimmed.slice(0, -1)
      continue
    }
    if (last === ')') {
      const opens = (trimmed.match(/\(/g) ?? []).length
      const closes = (trimmed.match(/\)/g) ?? []).length
      if (closes > opens) {
        trimmed = trimmed.slice(0, -1)
        continue
      }
    }
    if (last === ']') {
      const opens = (trimmed.match(/\[/g) ?? []).length
      const closes = (trimmed.match(/\]/g) ?? []).length
      if (closes > opens) {
        trimmed = trimmed.slice(0, -1)
        continue
      }
    }
    break
  }
  return isUserLinkURL(trimmed) ? trimmed : undefined
}

const NAMED_XML_ENTITIES: Record<string, string> = {
  amp: '&',
  lt: '<',
  gt: '>',
  quot: '"',
  apos: "'",
}

function decodeXMLEntities(value: string): string {
  return value.replaceAll(
    /&(?:#(\d+)|#x([0-9a-f]+)|(amp|lt|gt|quot|apos));/gi,
    (match, dec: string | undefined, hex: string | undefined, named: string | undefined) => {
      if (dec !== undefined) {
        const code = Number(dec)
        return Number.isInteger(code) && code >= 0x20 && code <= 0x10ffff
          ? String.fromCodePoint(code)
          : match
      }
      if (hex !== undefined) {
        const code = Number.parseInt(hex, 16)
        return Number.isInteger(code) && code >= 0x20 && code <= 0x10ffff
          ? String.fromCodePoint(code)
          : match
      }
      return NAMED_XML_ENTITIES[named?.toLowerCase() ?? ''] ?? match
    },
  )
}

/** Validate a standalone, whitespace-free URL without stripping trailing punctuation like `!`. */
function exactUserLinkURL(raw: string): string | undefined {
  const trimmed = raw.trim()
  if (!trimmed || /\s/.test(trimmed)) return undefined
  return isUserLinkURL(trimmed) ? trimmed : undefined
}

function parseHTMLTagAttrs(tag: string): Map<string, string> {
  const attrs = new Map<string, string>()
  for (const attr of tag.matchAll(
    /([a-zA-Z_:][-a-zA-Z0-9_:.]*)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'=<>`]+))/g,
  )) {
    const name = attr[1]?.toLowerCase()
    const value = attr[2] ?? attr[3] ?? attr[4] ?? ''
    if (name) attrs.set(name, value)
  }
  return attrs
}

/** Extract the `content` attribute of a `<meta>` tag matching `property` regardless of attribute order or quoting. */
function extractMetaContent(html: string, property: string): string | undefined {
  const target = property.toLowerCase()
  for (const tag of html.matchAll(/<meta\b[^>]*>/gi)) {
    const attrs = parseHTMLTagAttrs(tag[0])
    const prop = (attrs.get('property') ?? attrs.get('name'))?.trim().toLowerCase()
    const content = attrs.get('content')?.trim()
    if (prop === target && content) return decodeXMLEntities(content)
  }
  return undefined
}

/** Extract the `href` of `<link rel="canonical">` regardless of attribute order or quoting. */
function extractCanonicalLink(html: string): string | undefined {
  for (const tag of html.matchAll(/<link\b[^>]*>/gi)) {
    const attrs = parseHTMLTagAttrs(tag[0])
    const relTokens = (attrs.get('rel') ?? '').trim().toLowerCase().split(/\s+/)
    const href = attrs.get('href')?.trim()
    if (relTokens.includes('canonical') && href) return decodeXMLEntities(href)
  }
  return undefined
}

function readBigEndianUInt(bytes: Uint8Array, offset: number, size: number): number | undefined {
  if (size <= 0 || size > 6 || offset < 0 || offset + size > bytes.length) return undefined
  let value = 0
  for (let i = 0; i < size; i++) {
    value = value * 256 + bytes[offset + i]!
  }
  return value
}

/**
 * Parse exact-length ASCII (0x5n) and UTF-16BE (0x6n) strings from an Apple binary plist
 * (bplist00) using its trailer and offset table, avoiding adjacent-object marker corruption.
 */
function parseBinaryPlistStrings(bytes: Uint8Array): string[] | undefined {
  if (bytes.length < 40) return undefined
  const header = new TextDecoder('ascii').decode(bytes.subarray(0, 8))
  if (header !== 'bplist00') return undefined
  const trailer = bytes.length - 32
  const offsetIntSize = bytes[trailer + 6]!
  const numObjects = readBigEndianUInt(bytes, trailer + 10, 6)
  const offsetTableOffset = readBigEndianUInt(bytes, trailer + 26, 6)
  if (
    offsetIntSize < 1 ||
    offsetIntSize > 4 ||
    numObjects === undefined ||
    numObjects === 0 ||
    numObjects > 10_000 ||
    offsetTableOffset === undefined ||
    offsetTableOffset < 8 ||
    offsetTableOffset + numObjects * offsetIntSize > trailer
  ) {
    return undefined
  }
  const strings: string[] = []
  const asciiDecoder = new TextDecoder('latin1')
  const utf16Decoder = new TextDecoder('utf-16be')
  for (let i = 0; i < numObjects; i++) {
    const objOffset = readBigEndianUInt(bytes, offsetTableOffset + i * offsetIntSize, offsetIntSize)
    if (objOffset === undefined || objOffset < 8 || objOffset >= offsetTableOffset) return undefined
    const marker = bytes[objOffset]!
    const kind = marker & 0xf0
    if (kind !== 0x50 && kind !== 0x60) continue
    let count = marker & 0x0f
    let dataStart = objOffset + 1
    if (count === 0x0f) {
      if (dataStart >= offsetTableOffset) return undefined
      const intMarker = bytes[dataStart]!
      if ((intMarker & 0xf0) !== 0x10) return undefined
      const intSize = 1 << (intMarker & 0x0f)
      const parsedCount = readBigEndianUInt(bytes, dataStart + 1, intSize)
      if (parsedCount === undefined) return undefined
      count = parsedCount
      dataStart += 1 + intSize
    }
    const byteLength = kind === 0x60 ? count * 2 : count
    if (dataStart + byteLength > offsetTableOffset) return undefined
    const slice = bytes.subarray(dataStart, dataStart + byteLength)
    strings.push(kind === 0x60 ? utf16Decoder.decode(slice) : asciiDecoder.decode(slice))
  }
  return strings
}

function extractURLsFromText(text: string): string[] {
  const found: string[] = []
  const seen = new Set<string>()
  for (const match of text.matchAll(/https?:\/\/[^\s<>"'\x00-\x1f\x7f\uFFFC]+/gi)) {
    const url = cleanURL(match[0])
    if (url && !seen.has(url)) {
      seen.add(url)
      found.push(url)
    }
  }
  return found
}

function decodeUTF16BEPrintable(bytes: Uint8Array, startOffset = 0): string {
  // Binary Apple plists (bplist00 / LPLinkMetadata) can store strings as UTF-16BE at any offset.
  let out = ''
  for (let i = startOffset; i + 1 < bytes.length; i += 2) {
    const code = (bytes[i]! << 8) | bytes[i + 1]!
    out += code >= 0x20 && code <= 0x7e ? String.fromCharCode(code) : ' '
  }
  return out
}

function extractLinkCardsFromJSON(
  value: unknown,
  seenURLs: Set<string>,
  notes: string[],
  depth = 0,
): void {
  if (value === null || value === undefined || depth > 8) return
  if (typeof value === 'string') {
    const url = cleanURL(value.trim())
    if (url && !seenURLs.has(url)) {
      seenURLs.add(url)
      notes.push(`Shared link: ${url}`)
    }
    return
  }
  if (Array.isArray(value)) {
    for (const item of value) extractLinkCardsFromJSON(item, seenURLs, notes, depth + 1)
    return
  }
  if (typeof value !== 'object') return
  const record = value as Record<string, unknown>
  const urlCandidate = [
    record.url,
    record.uri,
    record.link,
    record.openUrl,
    record.webUrl,
    record.canonicalUrl,
    record.originalUrl,
  ].find((entry): entry is string => typeof entry === 'string')
  const titleCandidate = [record.title, record.name, record.headline].find(
    (entry): entry is string => typeof entry === 'string' && entry.trim() !== '',
  )
  const descCandidate = [record.description, record.subtitle].find(
    (entry): entry is string => typeof entry === 'string' && entry.trim() !== '',
  )
  if (urlCandidate) {
    const url = cleanURL(urlCandidate.trim())
    if (url && !seenURLs.has(url)) {
      seenURLs.add(url)
      const label = [titleCandidate?.trim(), descCandidate?.trim()].filter(Boolean).join(' — ')
      notes.push(label ? `Shared link (${label}): ${url}` : `Shared link: ${url}`)
    }
  }
  for (const [key, nested] of Object.entries(record)) {
    if (key === 'fileUri' || key === 'thumbnailUri') continue
    extractLinkCardsFromJSON(nested, seenURLs, notes, depth + 1)
  }
}

/**
 * Extract shared URLs and card metadata from iOS RCS link cards, .url/.webloc shortcuts,
 * binary plist LPLinkMetadata attachments, HTML link previews, and vCard place cards.
 */
function extractLinkCardNotes(
  bytes: Uint8Array,
  contentType: string,
  filename?: string,
): string[] {
  const normalizedType = contentType.split(';')[0]?.trim().toLowerCase() ?? ''
  const utf8 = new TextDecoder('utf-8', { fatal: false }).decode(bytes)
  const trimmed = utf8.trim()

  // vCard (for example Apple Maps place cards or contact cards).
  if (
    normalizedType === 'text/vcard' ||
    normalizedType === 'text/x-vcard' ||
    normalizedType === 'text/directory' ||
    /^BEGIN:VCARD/i.test(trimmed)
  ) {
    const unfolded = utf8.replace(/\r?\n[ \t]/g, '')
    const lines = unfolded.split(/\r?\n/)
    const name = lines
      .find((line) => /^FN(?:;[^:]*)?:/i.test(line))
      ?.replace(/^FN(?:;[^:]*)?:/i, '')
      .trim()
    const address = lines
      .find((line) => /^ADR(?:;[^:]*)?:/i.test(line))
      ?.replace(/^ADR(?:;[^:]*)?:/i, '')
      .split(';')
      .map((part) => part.trim())
      .filter(Boolean)
      .join(', ')
    const urls = lines
      .filter((line) => /^(?:item\d+\.)?URL(?:;[^:]*)?:/i.test(line))
      .map((line) => cleanURL(line.replace(/^(?:item\d+\.)?URL(?:;[^:]*)?:/i, '').trim()))
      .filter((url): url is string => Boolean(url))
    const parts = [name, address, ...urls].filter(Boolean)
    return parts.length > 0 ? [`Shared card: ${parts.join(' — ')}`] : []
  }

  // JSON link/card payloads.
  if (normalizedType === 'application/json' || trimmed.startsWith('{') || trimmed.startsWith('[')) {
    const parsed = parseJSON(trimmed)
    if (parsed !== undefined) {
      const notes: string[] = []
      extractLinkCardsFromJSON(parsed, new Set(), notes)
      if (notes.length > 0) return notes
    }
  }

  // Apple binary plists (bplist00 / LPLinkMetadata): parse exact-length string objects first so
  // adjacent plist markers are never glued onto URLs; fall back to scanning only if malformed.
  if (bytes.length >= 8 && utf8.startsWith('bplist00')) {
    const parsedStrings = parseBinaryPlistStrings(bytes)
    const urls: string[] = []
    const seen = new Set<string>()
    const addExact = (candidate: string | undefined) => {
      const url = candidate ? exactUserLinkURL(candidate) : undefined
      if (url && !seen.has(url)) {
        seen.add(url)
        urls.push(url)
      }
      return Boolean(url)
    }
    const addProse = (candidate: string) => {
      for (const url of extractURLsFromText(candidate)) {
        if (!seen.has(url)) {
          seen.add(url)
          urls.push(url)
        }
      }
    }
    if (parsedStrings) {
      for (const value of parsedStrings) {
        // If the string is already a complete standalone URL, keep it intact without prose scanning.
        if (!addExact(value)) addProse(value)
      }
    } else {
      addProse(utf8)
      addProse(decodeUTF16BEPrintable(bytes, 0))
      addProse(decodeUTF16BEPrintable(bytes, 1))
    }
    return urls.map((url) => `Shared link: ${url}`)
  }

  // XML .webloc plist, .url shortcut, or HTML link preview.
  const rawTitle =
    /<key>\s*title\s*<\/key>\s*<string>([^<]+)<\/string>/i.exec(utf8)?.[1]?.trim() ||
    /<title>([^<]+)<\/title>/i.exec(utf8)?.[1]?.trim()
  const xmlTitle = extractMetaContent(utf8, 'og:title') ?? (rawTitle ? decodeXMLEntities(rawTitle) : undefined)

  const iniURL = /^URL\s*=\s*(.+)$/im.exec(utf8)?.[1]?.trim()
  const rawPlistURL = /<key>\s*URL\s*<\/key>\s*<string>([^<]+)<\/string>/i.exec(utf8)?.[1]?.trim()
  const plistURL = rawPlistURL ? decodeXMLEntities(rawPlistURL) : undefined
  const htmlURL = extractMetaContent(utf8, 'og:url') ?? extractCanonicalLink(utf8)

  const urls: string[] = []
  const seen = new Set<string>()
  const addExact = (candidate: string | undefined) => {
    const url = candidate ? exactUserLinkURL(candidate) : undefined
    if (url && !seen.has(url)) {
      seen.add(url)
      urls.push(url)
    }
  }
  addExact(iniURL)
  addExact(plistURL)
  addExact(htmlURL)
  const isHTML =
    normalizedType === 'text/html' || /^(?:<!doctype\s+html|<html\b)/i.test(trimmed)
  // Only fall back to free-text scanning on non-HTML inputs when no structured URL was found, so
  // real .webloc DTDs (apple.com/DTDs/PropertyList-1.0.dtd) and HTML asset URLs aren't leaked.
  if (urls.length === 0 && !isHTML) {
    const textToScan =
      normalizedType === 'text/uri-list'
        ? utf8
            .split(/\r?\n/)
            .filter((line) => !line.trimStart().startsWith('#'))
            .join('\n')
        : utf8
    for (const url of extractURLsFromText(textToScan)) {
      if (!seen.has(url)) {
        seen.add(url)
        urls.push(url)
      }
    }
  }

  if (urls.length === 0) return []
  const isLinkFilename = Boolean(filename && /\.(?:url|webloc|uri|uris|link)$/i.test(filename))
  // For plain-text files that aren't link files, only emit link notes when the file is essentially a link card.
  if (normalizedType === 'text/plain' && !isLinkFilename && !iniURL && trimmed.length > 512) {
    return []
  }
  return urls.map((url, index) =>
    index === 0 && xmlTitle ? `Shared link (${xmlTitle}): ${url}` : `Shared link: ${url}`,
  )
}

/** Message text plus bracketed notes for button payloads, shared links/locations, and attachment notes. */
export function inboundText(
  params: URLSearchParams,
  tapNote?: string,
  extraNotes: string[] = [],
): string {
  const notes: string[] = []
  const rawPayload = params.get('ButtonPayload')
  const payload = rawPayload?.startsWith(MODEL_BUTTON_ID_PREFIX)
    ? rawPayload.slice(MODEL_BUTTON_ID_PREFIX.length)
    : rawPayload?.startsWith(MODEL_ACTION_ID_PREFIX)
      ? rawPayload.slice(MODEL_ACTION_ID_PREFIX.length)
      : rawPayload
  const buttonText = params.get('ButtonText')
  if (payload)
    notes.push(`Tapped RCS button${buttonText ? ` "${buttonText}"` : ''} with payload: ${payload}`)
  if (tapNote) notes.push(tapNote)

  const interactive = params.get('InteractiveData')
  const interactiveData = parseJSON(interactive)
  const channelMetadata = parseJSON(params.get('ChannelMetadata'))
  const location = extractLocation(params, interactiveData, channelMetadata)
  if (location) {
    const address = params.get('Address') || params.get('Label')
    notes.push(
      `Shared location: ${location.latitude}, ${location.longitude}${address ? ` (${address})` : ''} https://maps.google.com/?q=${location.latitude},${location.longitude}`,
    )
  }

  // Strip iOS Object Replacement Characters (U+FFFC) that Messages inserts for inline link cards.
  const body = (params.get('Body') ?? '').replaceAll('\uFFFC', '').trim()

  // Extract any shared link cards carried in InteractiveData or ChannelMetadata separately so a URL
  // in ChannelMetadata never hides non-link InteractiveData.
  const seenURLs = new Set<string>([
    ...extractURLsFromText(body),
    ...extraNotes.flatMap(extractURLsFromText),
  ])
  const interactiveLinkNotes: string[] = []
  const channelLinkNotes: string[] = []
  extractLinkCardsFromJSON(interactiveData, seenURLs, interactiveLinkNotes)
  extractLinkCardsFromJSON(channelMetadata, seenURLs, channelLinkNotes)
  notes.push(...interactiveLinkNotes, ...channelLinkNotes)

  if (!location && interactive && interactiveLinkNotes.length === 0) {
    notes.push(`Interactive data: ${interactive}`)
  }

  notes.push(...extraNotes)

  // A button tap's Body repeats its title; keep it so the agent sees what the user saw.
  return [body, ...notes.map((note) => `[${note}]`)].filter(Boolean).join('\n')
}

type Env = Record<string, string | undefined>
type WaitUntil = (promise: Promise<unknown>) => void

export function createPersonalAgentAppFromEnv(
  env: Env,
  extras: { mediaBucket?: R2BucketLike; waitUntil?: WaitUntil } = {},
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

// Stateless Cloudflare Worker entrypoint: Omnara's API is the source of truth and delivery
// failures are handled via webhook retries and cron recovery rather than durable worker state.
export default {
  fetch(request: Request, bindings: unknown, ctx?: { waitUntil?: WaitUntil }) {
    return createPersonalAgentAppFromEnv(readEnv(bindings), {
      mediaBucket: readMediaBucket(bindings),
    }).app.fetch(request, bindings as Record<string, unknown>, ctx as never)
  },
  // Cloudflare Cron Triggers (wrangler.jsonc) call this once a minute.
  scheduled(_controller: unknown, bindings: unknown, ctx: { waitUntil: WaitUntil }) {
    ctx.waitUntil(
      createPersonalAgentAppFromEnv(readEnv(bindings), {
        mediaBucket: readMediaBucket(bindings),
      })
        .recover(AbortSignal.timeout(20_000))
        .catch((error: unknown) => console.error(`Recovery check failed (${describeError(error)}).`)),
    )
  },
}
