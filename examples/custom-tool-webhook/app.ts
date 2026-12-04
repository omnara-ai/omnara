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
import { Hono } from 'hono'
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
  return app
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

let cached: { key: string; app: Hono } | undefined
const entrypoint = new Hono<{ Bindings: Env }>()
entrypoint.all('*', (c) => {
  const env: Env =
    c.env && Object.keys(c.env).length > 0
      ? c.env
      : typeof process !== 'undefined'
        ? process.env
        : {}
  const key = JSON.stringify([
    env.OMNARA_API_KEY,
    env.OMNARA_ORG_ID,
    env.OMNARA_PROJECT_ID,
    env.OMNARA_AGENT_PROFILE_ID,
    env.OMNARA_API_URL,
    env.WEBHOOK_SIGNING_SECRET,
  ])
  if (!cached || cached.key !== key) cached = { key, app: createWebhookAppFromEnv(env) }
  return cached.app.fetch(c.req.raw)
})

export default entrypoint
