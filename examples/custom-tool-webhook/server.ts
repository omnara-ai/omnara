// Runs the receiver as a local Node server: `pnpm start`.
import { serve } from '@hono/node-server'

import { createWebhookAppFromEnv } from './app.js'

const app = createWebhookAppFromEnv(process.env)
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

// Stop accepting webhooks and let requests in progress finish. Anything cut off is
// redelivered by Omnara.
const close = () => server.close()
process.once('SIGTERM', close)
process.once('SIGINT', close)
