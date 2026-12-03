// Vercel Function entry point. The webhook URL is https://<project>.vercel.app/api/webhook.
import { Hono } from 'hono'

import { createWebhookAppFromEnv } from '../app.js'

let app: Hono | undefined

export function POST(request: Request) {
  app ??= new Hono().route('/api', createWebhookAppFromEnv(process.env))
  return app.fetch(request)
}
