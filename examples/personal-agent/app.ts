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
    value: ArrayBuffer | Uint8Array | string,
    options?: { httpMetadata?: { contentType?: string } },
  ): Promise<unknown>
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

  async function background(work: () => Promise<void>) {
    const promise = work()
    if (options.waitUntil) {
      options.waitUntil(promise)
      return
    }
    await promise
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

  async function publishArtifactToR2(
    artifactID: string,
    signal: AbortSignal,
    optionsOverride: { richCardOnly?: boolean; fieldPath?: string } = {},
  ): Promise<{ url: string; contentType: string }> {
    if (!options.mediaBucket || !options.mediaPublicBaseURL) {
      throw new Error(
        'Cannot send /artifacts/... media because MEDIA_BUCKET and MEDIA_PUBLIC_BASE_URL are not configured; pass a public https:// URL instead.',
      )
    }
    const path = { ...agentPath, artifactID }
    const [{ data: meta }, { data: blob }] = await Promise.all([
      sdk.getArtifact({ client, path, signal, throwOnError: true }),
      sdk.getArtifactContent({ client, path, parseAs: 'blob', signal, throwOnError: true }),
    ])
    const contentType = meta.content_type || blob.type || 'application/octet-stream'
    if (optionsOverride.richCardOnly && !isRichCardMedia(`https://x/${meta.filename ?? ''}`, contentType)) {
      throw new Error(
        `${optionsOverride.fieldPath ?? 'media_url'}: RCS cards and carousels only support image or video media (got ${contentType}); use kind "media" for PDFs or audio`,
      )
    }
    const ext = extensionFor(meta.filename, contentType)
    const key = `outbound/${artifactID}/${crypto.randomUUID()}${ext ? `.${ext}` : ''}`
    await options.mediaBucket.put(key, await blob.arrayBuffer(), {
      httpMetadata: { contentType },
    })
    return { url: `${options.mediaPublicBaseURL.replace(/\/+$/, '')}/${key}`, contentType }
  }

  async function resolveMediaURL(
    ref: string,
    signal: AbortSignal,
    optionsOverride: { richCardOnly?: boolean; fieldPath?: string } = {},
  ): Promise<{ url: string; contentType?: string }> {
    const artifactID = parseArtifactPath(ref)
    return artifactID ? publishArtifactToR2(artifactID, signal, optionsOverride) : { url: ref }
  }

  async function resolveOutboundMedia(
    message: SendUserMessageInput,
    signal: AbortSignal,
  ): Promise<{ message: SendUserMessageInput; mediaContentType?: string }> {
    if (message.kind === 'media' && message.media_url) {
      const resolved = await resolveMediaURL(message.media_url, signal)
      return {
        message: { ...message, media_url: resolved.url },
        mediaContentType: resolved.contentType,
      }
    }
    if (message.kind === 'card' && message.card?.media_url) {
      const resolved = await resolveMediaURL(message.card.media_url, signal, {
        richCardOnly: true,
        fieldPath: 'card.media_url',
      })
      return {
        message: {
          ...message,
          card: { ...message.card, media_url: resolved.url },
        },
        mediaContentType: resolved.contentType,
      }
    }
    if (message.kind === 'carousel' && message.carousel) {
      const cards = await Promise.all(
        message.carousel.cards.map(async (card, index) => {
          const resolved = await resolveMediaURL(card.media_url, signal, {
            richCardOnly: true,
            fieldPath: `carousel.cards[${index}].media_url`,
          })
          return { ...card, media_url: resolved.url }
        }),
      )
      return { message: { ...message, carousel: { cards } } }
    }
    return { message }
  }

  const sendUserMessage: CustomToolHandler = async ({ toolCallID, input, signal }) => {
    const parsed = validateSendUserMessages(input)
    if (!parsed.ok) {
      return failed(
        `Nothing was sent. Fix these iOS RCS problems and call send_user_message again:\n- ${parsed.errors.join('\n- ')}`,
      )
    }
    let resolved: { message: SendUserMessageInput; mediaContentType?: string }[]
    try {
      resolved = await Promise.all(
        parsed.value.map((message) => resolveOutboundMedia(message, signal)),
      )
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

    const summary =
      plans.length === 1
        ? `Sent a ${resolved[0]!.message.kind} message to the user's phone.`
        : `Sent ${plans.length} messages in order to the user's phone.`
    const resultBody: SubmitToolCallResultRequest = {
      outcome: 'succeeded',
      content_blocks: [{ type: 'text', text: summary }],
    }

    // Fire Twilio Messages.json (Hop 4) and Omnara submitToolCallResult (Hop 5) in parallel
    // once validation, R2 uploads, and Content API templates have all succeeded.
    const twilioSend = (async () => {
      for (let index = 0; index < plans.length; index++) {
        await twilio.sendPrepared(plans[index]!, target(signal), contentSids[index])
      }
    })()

    const omnaraSubmit = sdk.submitToolCallResult({
      client,
      path: { ...agentPath, toolCallID },
      body: resultBody,
      signal,
      throwOnError: true,
    })

    const [twilioOutcome, submitOutcome] = await Promise.allSettled([twilioSend, omnaraSubmit])
    if (twilioOutcome.status === 'rejected') {
      signal.throwIfAborted()
      console.error(
        `Twilio send failed for ${toolCallID} (${describeError(twilioOutcome.reason)}).`,
      )
      if (submitOutcome.status === 'rejected') {
        // Omnara hasn't accepted a result yet, so report the Twilio error back to the agent.
        return failed(
          `Twilio could not send the message (${describeError(twilioOutcome.reason)}).`,
        )
      }
      return { outcome: 'deferred' }
    }

    if (submitOutcome.status === 'rejected') {
      const error = submitOutcome.reason
      if (error instanceof ApiError && error.status === 409 && error.code === 'tool_call_already_completed') {
        return { outcome: 'deferred' }
      }
      if (error instanceof ApiError && [400, 413, 422].includes(error.status)) {
        console.error(
          `Result rejected for ${toolCallID}; inspect the payload and submit a corrected or explicit failed result (${describeError(error)}).`,
        )
        return { outcome: 'deferred' }
      }
      // Transient Omnara failure: hand back to createCustomToolWorker so it surfaces CustomToolDeliveryError (500).
      return resultBody
    }

    return { outcome: 'deferred' }
  }

  const worker = createCustomToolWorker({
    client,
    path: { orgID: options.orgID, projectID: options.projectID },
    tools: { send_user_message: sendUserMessage },
  })

  async function* openInteractions(signal?: AbortSignal) {
    let cursor: string | undefined
    do {
      signal?.throwIfAborted()
      const { data: page } = await sdk.listAgentInteractions({
        client,
        path: agentPath,
        query: { state: 'open', cursor },
        signal,
        throwOnError: true,
      })
      yield* page.data
      cursor = page.next_cursor ?? undefined
    } while (cursor !== undefined)
  }

  async function findOpenInteraction(id: string, signal?: AbortSignal) {
    for await (const interaction of openInteractions(signal))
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
      await background(() => syncTyping(AbortSignal.timeout(4_500)))
      return c.body(null, 204)
    }
    const interaction = payload.data.interaction_update
    if (interaction) {
      try {
        await onInteractionUpdate(interaction, signal)
      } catch (error) {
        console.error(
          `Presenting interaction ${interaction.id} failed; Omnara will redeliver the webhook (${describeError(error)}).`,
        )
        return c.text('interaction failed', 500)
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
    if (!sentToUser) await background(() => syncTyping(AbortSignal.timeout(4_500)))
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
      const interaction = await findOpenInteraction(tap.interactionID, signal)
      const question = interaction?.request.questions[tap.question]
      const option = question?.options[tap.option]
      if (interaction && option && interaction.request.questions.length === 1) {
        if (option.allows_text) {
          // The next text message answers it as steering, which cancels the open question.
          const prompt: TwilioSendPlan = {
            kind: 'message',
            body: `Reply with your answer for "${option.label}".`,
          }
          await twilio.sendRcsMessage(prompt, target(signal))
          return false
        }
        try {
          await sdk.resolveAgentInteraction({
            client,
            path: { ...agentPath, interactionID: interaction.id },
            body: { answers: [{ option_indices: [tap.option] }], ...actor() },
            signal,
            throwOnError: true,
          })
        } catch (error) {
          // Already resolved, for example by Twilio redelivering the same tap.
          if (!(error instanceof ApiError && error.status === 409)) throw error
        }
        return true
      }
      const where = question
        ? `question ${tap.question + 1} ("${question.prompt}"), option ${tap.option + 1}${option ? ` ("${option.label}")` : ''}`
        : `question ${tap.question + 1}, option ${tap.option + 1}`
      tapNote = interaction
        ? `The user tapped an answer to ${where} of your multi-question prompt "${interaction.request.title}".`
        : `The user tapped an answer to ${where} of interaction ${tap.interactionID}, which is no longer open.`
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
      console.warn(`Rejected inbound Twilio webhook (${params.get('MessageSid') ?? 'no-sid'}): invalid signature.`)
      return c.text('invalid signature', 403)
    }
    const inboundAccountSid = params.get('AccountSid')
    if (inboundAccountSid !== options.twilioAccountSid) {
      console.warn(`Rejected inbound Twilio webhook (${params.get('MessageSid') ?? 'no-sid'}): invalid AccountSid.`)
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
        return twiml(c)
      }
      console.error(`Could not deliver the inbound message to Omnara (${describeError(error)}).`)
      return c.text('delivery failed', 500)
    }
    // Only after Omnara accepted the input, so the user never sees "typing" for a lost message.
    if (accepted) await background(() => sendTyping(AbortSignal.timeout(4_500)))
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
  // Only recovers ready custom tool calls; open interactions stay in Omnara and are presented
  // from interaction_update webhooks so the 1-minute cron never re-texts unanswered questions.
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

type WaitUntil = (promise: Promise<unknown>) => void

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

// Stateless Cloudflare Worker entrypoint: construct from bindings on each request / cron tick.
export default {
  fetch(request: Request, bindings: unknown, ctx?: { waitUntil?: WaitUntil }) {
    const waitUntil =
      typeof ctx?.waitUntil === 'function' ? (p: Promise<unknown>) => ctx.waitUntil!(p) : undefined
    return createPersonalAgentAppFromEnv(readEnv(bindings), {
      mediaBucket: readMediaBucket(bindings),
      waitUntil,
    }).app.fetch(request)
  },
  // Cloudflare Cron Triggers (wrangler.jsonc) call this once a minute.
  scheduled(_controller: unknown, bindings: unknown, ctx: { waitUntil: WaitUntil }) {
    ctx.waitUntil(
      createPersonalAgentAppFromEnv(readEnv(bindings), {
        mediaBucket: readMediaBucket(bindings),
      })
        .recover()
        .catch((error: unknown) => console.error(`Recovery check failed (${describeError(error)}).`)),
    )
  },
}
