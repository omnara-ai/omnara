import {
  ApiError,
  bearerToken,
  createCustomToolWorker,
  createOmnaraClient,
  CustomToolDeliveryError,
  type CustomToolHandler,
  type OmnaraClient,
  verifyEventWebhook,
} from '@omnara/sdk'
import { type Context, Hono } from 'hono'
import { bodyLimit } from 'hono/body-limit'

const textLength: CustomToolHandler = async ({ input }) =>
  typeof input.text === 'string'
    ? {
        outcome: 'succeeded',
        content_blocks: [
          {
            type: 'structured_data',
            value: { length: Array.from(input.text).length },
          },
        ],
      }
    : {
        outcome: 'failed',
        content_blocks: [{ type: 'text', text: 'text must be a string' }],
      }

function describeError(error: unknown): string {
  const cause = error instanceof CustomToolDeliveryError ? error.cause : error
  if (cause instanceof ApiError) {
    return `HTTP ${cause.status}${cause.code ? ` (${cause.code})` : ''}`
  }
  if (cause instanceof Error) return `${cause.name}: ${cause.message}`
  return 'unknown error'
}

export function createWebhookApp(options: {
  client: OmnaraClient
  orgID: string
  projectID: string
  agentProfileID?: string
  signingSecret: string
}) {
  const worker = createCustomToolWorker({
    client: options.client,
    path: { orgID: options.orgID, projectID: options.projectID },
    agentProfileID: options.agentProfileID,
    tools: { text_length: textLength },
  })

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
    if (payload.event !== 'tool_call_update') return c.body(null, 204)
    try {
      await worker.handle(payload.data, {
        signal: AbortSignal.any([c.req.raw.signal, AbortSignal.timeout(4_500)]),
      })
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
      const callInfo = error instanceof CustomToolDeliveryError ? ` for ${error.call.toolCallID}` : ''
      console.error(
        `Custom tool processing failed${callInfo}; Omnara will redeliver the webhook (${describeError(error)}).`,
      )
      return c.text('tool call failed', 500)
    }
    return c.body(null, 204)
  })

  async function recover(signal?: AbortSignal) {
    let cursor: string | undefined
    do {
      signal?.throwIfAborted()
      const page = await worker.check({ cursor, signal })
      for (const { call, outcome } of page.results) {
        if (outcome.status === 'failed') {
          console.error(`Recovery failed for ${call.toolCallID} (${describeError(outcome.error)}).`)
        }
      }
      cursor = page.nextCursor ?? undefined
    } while (cursor !== undefined)
  }

  return { app, recover }
}

type Env = Record<string, string | undefined>

export function createWebhookAppFromEnv(env: Env) {
  function required(name: string) {
    const value = env[name]
    if (!value) throw new Error(`set ${name}`)
    return value
  }
  return createWebhookApp({
    client: createOmnaraClient({
      baseUrl: env.OMNARA_API_URL || 'https://api.omnara.com/v1',
      auth: bearerToken(required('OMNARA_API_KEY')),
      maxRetries: 0,
      timeoutMs: 4_500,
    }),
    orgID: required('OMNARA_ORG_ID'),
    projectID: required('OMNARA_PROJECT_ID'),
    agentProfileID: env.OMNARA_AGENT_PROFILE_ID || undefined,
    signingSecret: required('WEBHOOK_SIGNING_SECRET'),
  })
}

type Runtime = ReturnType<typeof createWebhookApp> & { key: string; lastRecovery: number; recovering?: Promise<void> }
type WaitUntil = (promise: Promise<unknown>) => void

let runtime: Runtime | undefined

// Workers pass bindings as the second fetch argument; Vercel passes { waitUntil } there
// and keeps the variables in process.env. Keep only string values from both.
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

function runtimeFor(env: Env): Runtime {
  const key = JSON.stringify([
    env.OMNARA_API_KEY,
    env.OMNARA_ORG_ID,
    env.OMNARA_PROJECT_ID,
    env.OMNARA_AGENT_PROFILE_ID,
    env.OMNARA_API_URL,
    env.WEBHOOK_SIGNING_SECRET,
  ])
  if (runtime?.key !== key) runtime = { ...createWebhookAppFromEnv(env), key, lastRecovery: 0 }
  return runtime
}

// Webhook redelivery stops after ten minutes, so a recovery pass picks up calls that are
// still ready after that. Webhooks start at most one pass a minute; the cron always runs
// one unless a pass is already in progress.
function recoverIfDue(current: Runtime, force = false): Promise<void> | undefined {
  if (current.recovering || (!force && Date.now() - current.lastRecovery < 60_000)) return undefined
  current.lastRecovery = Date.now()
  current.recovering = current
    .recover()
    .catch((error: unknown) => console.error(`Recovery check failed (${describeError(error)}).`))
    .finally(() => {
      current.recovering = undefined
    })
  return current.recovering
}

function waitUntilFor(c: Context): WaitUntil | undefined {
  try {
    const ctx = c.executionCtx
    return (promise) => ctx.waitUntil(promise)
  } catch {
    const context = c.env as { waitUntil?: unknown } | undefined
    const waitUntil = context?.waitUntil
    return typeof waitUntil === 'function' ? (promise) => waitUntil.call(context, promise) : undefined
  }
}

const entrypoint = new Hono()
entrypoint.all('*', async (c) => {
  const current = runtimeFor(readEnv(c.env))
  const response = await current.app.fetch(c.req.raw)
  // Only a signed webhook (204, or 500 when its result wasn't delivered) starts a pass, and
  // only where the platform keeps it running after the response.
  const waitUntil = waitUntilFor(c)
  if (waitUntil && (response.status === 204 || response.status === 500)) {
    const pass = recoverIfDue(current)
    if (pass) waitUntil(pass)
  }
  return response
})

// Cloudflare Cron Triggers (wrangler.jsonc) call this once a minute.
const scheduled = (_controller: unknown, bindings: unknown, ctx: { waitUntil: WaitUntil }) => {
  const pass = recoverIfDue(runtimeFor(readEnv(bindings)), true)
  if (pass) ctx.waitUntil(pass)
}

export default Object.assign(entrypoint, { scheduled })
