import { serve } from '@hono/node-server'

import { createWebhookAppFromEnv } from './app.js'

const { app, recover } = createWebhookAppFromEnv(process.env)
const server = serve(
  {
    fetch: app.fetch,
    port: Number(process.env.PORT ?? 3000),
    hostname: '127.0.0.1',
  },
  (info) => {
    console.log(`webhook receiver listening on http://127.0.0.1:${info.port}/webhook`)
  },
)

let timer: NodeJS.Timeout | undefined
async function recoverLoop() {
  try {
    await recover()
  } catch (error) {
    console.error('Recovery check failed:', error instanceof Error ? error.message : error)
  }
  timer = setTimeout(recoverLoop, 60_000)
}
void recoverLoop()

const close = () => {
  clearTimeout(timer)
  server.close()
}
process.once('SIGTERM', close)
process.once('SIGINT', close)
