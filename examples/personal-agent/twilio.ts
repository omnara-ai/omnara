import type { TwilioSendPlan } from './rcs.js'

// Web-standard only (fetch, crypto.subtle, btoa) so it runs unchanged on Workers, Vercel, and Node 22+.

export class TwilioError extends Error {
  constructor(
    readonly status: number,
    message: string,
    readonly code?: number,
  ) {
    super(message)
    this.name = 'TwilioError'
  }
}

export interface SendTarget {
  /** The recipient's E.164 phone number. */
  to: string
  /** Direct RCS sender, such as rcs:my_agent. */
  rcsSenderId: string
  signal?: AbortSignal
}

export function normalizePhoneNumber(value: string): string {
  const stripped = value
    .trim()
    .replace(/^rcs:/i, '')
    .replace(/[\s().-]/g, '')
  return stripped.startsWith('+') ? stripped : `+${stripped}`
}

export function samePhoneNumber(
  a: string | null | undefined,
  b: string | null | undefined,
): boolean {
  return Boolean(a && b) && normalizePhoneNumber(a ?? '') === normalizePhoneNumber(b ?? '')
}

export function ensureRcsPrefix(value: string): string {
  const trimmed = value.trim()
  return /^rcs:/i.test(trimmed) ? trimmed : `rcs:${trimmed}`
}

export function base64Encode(bytes: Uint8Array): string {
  const chunks: string[] = []
  for (let offset = 0; offset < bytes.length; offset += 0x8000) {
    chunks.push(String.fromCharCode(...bytes.subarray(offset, offset + 0x8000)))
  }
  return btoa(chunks.join(''))
}

function timingSafeEqual(a: string, b: string): boolean {
  const left = new TextEncoder().encode(a)
  const right = new TextEncoder().encode(b)
  if (left.length !== right.length) return false
  let diff = 0
  for (let i = 0; i < left.length; i++) diff |= left[i]! ^ right[i]!
  return diff === 0
}

/**
 * Twilio's webhook signature: HMAC-SHA1 over the full request URL followed by every POST
 * parameter as key + value, sorted by key, keyed with the auth token and Base64-encoded.
 */
export async function verifyTwilioSignature(options: {
  authToken: string
  signature: string | null | undefined
  url: string
  params: URLSearchParams | Iterable<[string, string]>
}): Promise<boolean> {
  if (!options.signature) return false
  const pairs = [...options.params].sort(([a, av], [b, bv]) =>
    a < b ? -1 : a > b ? 1 : av < bv ? -1 : av > bv ? 1 : 0,
  )
  const data = options.url + pairs.map(([key, value]) => key + value).join('')
  const encoder = new TextEncoder()
  const key = await crypto.subtle.importKey(
    'raw',
    encoder.encode(options.authToken),
    { name: 'HMAC', hash: 'SHA-1' },
    false,
    ['sign'],
  )
  const digest = await crypto.subtle.sign('HMAC', key, encoder.encode(data))
  return timingSafeEqual(base64Encode(new Uint8Array(digest)), options.signature)
}

export interface TwilioClientOptions {
  accountSid: string
  authToken: string
  fetch?: typeof fetch
}

export function createTwilioClient(options: TwilioClientOptions) {
  const fetchImpl = options.fetch ?? ((input, init) => globalThis.fetch(input, init))
  const authorization = `Basic ${btoa(`${options.accountSid}:${options.authToken}`)}`
  const messagesURL = `https://api.twilio.com/2010-04-01/Accounts/${encodeURIComponent(options.accountSid)}/Messages.json`

  async function request(url: string, init: RequestInit): Promise<Record<string, unknown>> {
    const response = await fetchImpl(url, {
      ...init,
      headers: { Authorization: authorization, ...init.headers },
    })
    const text = await response.text()
    let body: Record<string, unknown> = {}
    try {
      const parsed: unknown = text ? JSON.parse(text) : {}
      if (typeof parsed === 'object' && parsed !== null) body = parsed as Record<string, unknown>
    } catch {}
    if (!response.ok) {
      const message = typeof body.message === 'string' ? body.message : response.statusText
      throw new TwilioError(
        response.status,
        `Twilio HTTP ${response.status}: ${message}`,
        typeof body.code === 'number' ? body.code : undefined,
      )
    }
    return body
  }

  const json = (body: unknown, signal?: AbortSignal): RequestInit => ({
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
    signal,
  })

  async function createContentSid(plan: Extract<TwilioSendPlan, { kind: 'content' }>, signal?: AbortSignal) {
    const created = await request(
      'https://content.twilio.com/v1/Content',
      json(plan.content, signal),
    )
    if (typeof created.sid !== 'string') throw new Error('Twilio Content API returned no sid')
    return created.sid
  }

  async function sendPrepared(
    plan: TwilioSendPlan,
    target: SendTarget,
    precreatedContentSid?: string,
  ) {
    const form = new URLSearchParams()
    const phone = normalizePhoneNumber(target.to)
    form.set('From', ensureRcsPrefix(target.rcsSenderId))
    form.set('To', `rcs:${phone}`)
    let contentSid = precreatedContentSid
    if (plan.kind === 'content') {
      contentSid ??= await createContentSid(plan, target.signal)
      form.set('ContentSid', contentSid)
      if (plan.contentVariables && Object.keys(plan.contentVariables).length > 0) {
        form.set('ContentVariables', JSON.stringify(plan.contentVariables))
      }
    } else {
      if (plan.body) form.set('Body', plan.body)
      for (const url of plan.mediaUrl ?? []) form.append('MediaUrl', url)
    }
    const message = await request(messagesURL, {
      method: 'POST',
      headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
      body: form,
      signal: target.signal,
    })
    return { sid: typeof message.sid === 'string' ? message.sid : undefined, contentSid }
  }

  /** Send a plain Messages API plan, or create a Content API template and send its ContentSid. */
  async function sendRcsMessage(plan: TwilioSendPlan, target: SendTarget) {
    return sendPrepared(plan, target)
  }

  /** Pre-create any Content API templates in parallel so sequential sends don't wait on template creation. */
  async function prepareContentSids(plans: TwilioSendPlan[], signal?: AbortSignal) {
    return Promise.all(
      plans.map((plan) => (plan.kind === 'content' ? createContentSid(plan, signal) : undefined)),
    )
  }

  /**
   * Show the user that their message landed. Twilio Programmable Messaging exposes RCS typing
   * indicators at POST /v3/Indicators/Typing.json (up to 20 seconds or until a reply delivers),
   * and no standalone agent-to-user RCS read-receipt endpoint.
   */
  async function sendRcsTypingIndicator(options: {
    rcsSenderId: string
    userPhone: string
    signal?: AbortSignal
  }) {
    const from = ensureRcsPrefix(options.rcsSenderId)
    const to = ensureRcsPrefix(normalizePhoneNumber(options.userPhone))
    await request(
      'https://messaging.twilio.com/v3/Indicators/Typing.json',
      json({ channel: 'RCS', from, to, event: 'START' }, options.signal),
    )
  }

  function isTwilioHost(hostname: string): boolean {
    const lower = hostname.toLowerCase()
    return lower === 'twilio.com' || lower.endsWith('.twilio.com')
  }

  function filenameFromDisposition(header: string | null): string | undefined {
    if (!header) return undefined
    const utf8 = /filename\*\s*=\s*UTF-8''([^;\r\n]+)/i.exec(header)?.[1]
    if (utf8) {
      try {
        return decodeURIComponent(utf8).trim() || undefined
      } catch {}
    }
    const quoted = /filename\s*=\s*"([^"\r\n]+)"/i.exec(header)?.[1]
    if (quoted) return quoted.trim() || undefined
    return /filename\s*=\s*([^;\r\n]+)/i.exec(header)?.[1]?.trim() || undefined
  }

  /**
   * Download an inbound Twilio media URL. Sends Twilio Basic Auth only to *.twilio.com hosts,
   * following redirects manually so credentials are never forwarded to S3/CDN targets.
   */
  async function fetchMedia(
    url: string,
    fetchOptions: { maxBytes?: number | ((contentType: string) => number); signal?: AbortSignal } = {},
  ): Promise<{ bytes: Uint8Array; contentType: string; filename?: string }> {
    let current = new URL(url)
    if (current.protocol !== 'https:') throw new Error('media URL must use https')
    let response: Response | undefined
    for (let hop = 0; hop < 5; hop++) {
      const headers = isTwilioHost(current.hostname) ? { Authorization: authorization } : undefined
      response = await fetchImpl(current.toString(), {
        method: 'GET',
        headers,
        redirect: 'manual',
        signal: fetchOptions.signal,
      })
      if (response.status >= 300 && response.status < 400) {
        const location = response.headers.get('location')
        if (!location) break
        await response.body?.cancel().catch(() => {})
        current = new URL(location, current)
        if (current.protocol !== 'https:') throw new Error('media redirect must use https')
        continue
      }
      break
    }
    if (!response) throw new Error('no response fetching Twilio media')
    if (!response.ok) {
      await response.body?.cancel().catch(() => {})
      throw new TwilioError(response.status, `Twilio media HTTP ${response.status}`)
    }
    const contentType =
      response.headers.get('content-type')?.split(';')[0]?.trim().toLowerCase() || ''
    const maxBytes =
      typeof fetchOptions.maxBytes === 'function'
        ? fetchOptions.maxBytes(contentType)
        : (fetchOptions.maxBytes ?? 10 * 1024 * 1024)
    const declaredLength = Number(response.headers.get('content-length'))
    if (Number.isFinite(declaredLength) && declaredLength > maxBytes) {
      await response.body?.cancel().catch(() => {})
      throw new Error(`media exceeds ${maxBytes} bytes`)
    }
    let bytes: Uint8Array
    if (response.body) {
      const reader = response.body.getReader()
      const chunks: Uint8Array[] = []
      let total = 0
      try {
        while (true) {
          const { done, value } = await reader.read()
          if (done) break
          total += value.byteLength
          if (total > maxBytes) {
            throw new Error(`media exceeds ${maxBytes} bytes`)
          }
          chunks.push(value)
        }
      } catch (error) {
        await reader.cancel().catch(() => {})
        throw error
      }
      bytes = new Uint8Array(total)
      let offset = 0
      for (const chunk of chunks) {
        bytes.set(chunk, offset)
        offset += chunk.byteLength
      }
    } else {
      bytes = new Uint8Array(await response.arrayBuffer())
      if (bytes.byteLength > maxBytes) {
        throw new Error(`media exceeds ${maxBytes} bytes`)
      }
    }
    return {
      bytes,
      contentType,
      filename: filenameFromDisposition(response.headers.get('content-disposition')),
    }
  }

  return { sendRcsMessage, sendPrepared, prepareContentSids, sendRcsTypingIndicator, fetchMedia }
}

export type TwilioClient = ReturnType<typeof createTwilioClient>
