import { serve } from '@hono/node-server'

import { createPersonalAgentAppFromEnv } from './app.js'

const { app, recover } = createPersonalAgentAppFromEnv(process.env)
const server = serve(
  {
    fetch: app.fetch,
    port: Number(process.env.PORT ?? 3000),
    hostname: '127.0.0.1',
  },
  (info) => {
    console.log(`Omnara webhooks: http://127.0.0.1:${info.port}/webhook`)
    console.log(`Twilio inbound:  http://127.0.0.1:${info.port}/twilio/inbound`)
  },
)

const stop = new AbortController()
async function runRecovery() {
  try {
    await recover(stop.signal)
  } catch (error) {
    if (!stop.signal.aborted) {
      console.error('Recovery check failed:', error instanceof Error ? error.message : error)
    }
  }
}
void runRecovery()
const timer = setInterval(() => void runRecovery(), 60_000)

const close = () => {
  stop.abort()
  clearInterval(timer)
  server.close()
}
process.once('SIGTERM', close)
process.once('SIGINT', close)
