// Cloudflare Workers entry point. The webhook URL is https://<worker>.<subdomain>.workers.dev/webhook.
import type { Hono } from 'hono'

import { createWebhookAppFromEnv } from './app.js'

let app: Hono | undefined

export default {
  fetch(request: Request, env: Record<string, string | undefined>) {
    app ??= createWebhookAppFromEnv(env)
    return app.fetch(request)
  },
}
