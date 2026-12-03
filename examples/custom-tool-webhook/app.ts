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

/**
 * Runs each ready call before answering the webhook. A 2xx tells Omnara the result is in;
 * a 5xx (or no answer within Omnara's five-second request timeout) makes Omnara deliver the
 * notification again, with backoff, for up to ten minutes. The redelivery recomputes the
 * result, which is safe for text_length; Omnara keeps only the first result for a call.
 */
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
      // Bound the whole fetch + handler + submit flow inside Omnara's 5-second webhook timeout.
      await worker.handle(payload.data, { signal: AbortSignal.timeout(4_500) })
    } catch (error) {
      if (
        error instanceof CustomToolDeliveryError &&
        error.cause instanceof ApiError &&
        [400, 413, 422].includes(error.cause.status)
      ) {
        // Recomputing gives the same rejected result, so a redelivery can't help.
        console.error(
          `Result rejected for ${error.call.toolCallID}; inspect the payload and submit a corrected or explicit failed result.`,
          error.cause,
        )
        return c.body(null, 204)
      }
      console.error('Custom tool processing failed; Omnara will redeliver the webhook:', error)
      return c.text('tool call failed', 500)
    }
    return c.body(null, 204)
  })
  return app
}

type Env = Record<string, string | undefined>

/** Builds the app from environment variables, for every runtime this example deploys to. */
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
      // Let Omnara's webhook redelivery handle retries instead of exceeding the 5-second timeout.
      maxRetries: 0,
      timeoutMs: 4_500,
    }),
    orgID: required('OMNARA_ORG_ID'),
    projectID: required('OMNARA_PROJECT_ID'),
    agentProfileID: env.OMNARA_AGENT_PROFILE_ID || undefined,
    signingSecret: required('WEBHOOK_SIGNING_SECRET'),
  })
}

// Default export runs directly on Cloudflare Workers (c.env) and Vercel's Hono preset (process.env).
let cached: { env: Env; app: Hono } | undefined
const entrypoint = new Hono<{ Bindings: Env }>()
entrypoint.all('*', (c) => {
  const env: Env =
    c.env && Object.keys(c.env).length > 0
      ? c.env
      : typeof process !== 'undefined'
        ? process.env
        : {}
  if (!cached || cached.env !== env) cached = { env, app: createWebhookAppFromEnv(env) }
  return cached.app.fetch(c.req.raw)
})

export default entrypoint
