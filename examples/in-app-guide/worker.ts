// Cloudflare Workers entry point. Static files in dist/ are served by Workers assets;
// requests under /api/ come here first (see wrangler.jsonc).
import type { Hono } from 'hono'

import { createDemoApp, type DemoEnv } from './server/app.js'

let app: Hono | undefined

export default {
  fetch(request: Request, env: DemoEnv) {
    app ??= createDemoApp(env)
    return app.fetch(request)
  },
}
