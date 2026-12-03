// The demo's server: the guide route from ../guide/server.ts, plus an anonymous sign-in.
// It only uses web-standard APIs, so the same app runs under Vite in development, on
// Cloudflare Workers (default export below) and on Vercel (../api/index.ts).
import { Hono } from 'hono'

import { createGuideHandler, type GuideUser } from '../guide/server.js'
import { agentConfig } from './agent-config.js'

export type DemoEnv = Record<string, string | undefined>

const REQUIRED = ['OMNARA_API_KEY', 'OMNARA_ORG_ID', 'OMNARA_PROJECT_ID'] as const
const COOKIE = 'acme_demo_visitor'
const VISITOR_ID = /^[0-9a-f-]{36}$/

export function createDemoApp(env: DemoEnv) {
  const app = new Hono()
  const missing = REQUIRED.filter((name) => !env[name])

  // Each browser is one anonymous visitor: a random ID in a signed, HTTP-only cookie.
  // A real app uses its own session here instead.
  const secret = env.GUIDE_SESSION_SECRET || env.OMNARA_API_KEY || ''
  const enc = new TextEncoder()
  let key: Promise<CryptoKey> | undefined
  const hmacKey = () =>
    (key ??= crypto.subtle.importKey('raw', enc.encode(`visitor-cookie|${secret}`), { name: 'HMAC', hash: 'SHA-256' }, false, ['sign']))
  const sign = async (id: string) =>
    btoa(String.fromCharCode(...new Uint8Array(await crypto.subtle.sign('HMAC', await hmacKey(), enc.encode(id)))))
      .replace(/\+/g, '-')
      .replace(/\//g, '_')
      .replace(/=+$/, '')

  async function visitorId(req: Request): Promise<string | null> {
    const cookie = (req.headers.get('cookie') ?? '').split(/;\s*/).find((c) => c.startsWith(`${COOKIE}=`))
    const [id, sig] = (cookie?.slice(COOKIE.length + 1) ?? '').split('.')
    if (!id || !sig || !VISITOR_ID.test(id)) return null
    const expected = await sign(id)
    // Compare without stopping at the first difference.
    let diff = expected.length ^ sig.length
    for (let i = 0; i < Math.min(expected.length, sig.length); i++) diff |= expected.charCodeAt(i) ^ sig.charCodeAt(i)
    return diff === 0 ? id : null
  }

  app.post('/api/me', async (c) => {
    if (missing.length) return c.json({ configured: false, missing })
    if (!(await visitorId(c.req.raw))) {
      const id = crypto.randomUUID()
      const secure = new URL(c.req.url).protocol === 'https:' ? '; Secure' : ''
      c.header('Set-Cookie', `${COOKIE}=${id}.${await sign(id)}; Path=/; HttpOnly; SameSite=Lax; Max-Age=31536000${secure}`)
    }
    return c.json({ configured: true, showOnly: env.GUIDE_SHOW_ONLY === 'true' })
  })

  if (missing.length) {
    app.all('/api/guide/*', (c) => c.json({ error: `The guide is not configured: set ${missing.join(', ')}.` }, 503))
    return app
  }

  const guide = createGuideHandler({
    token: env.OMNARA_API_KEY!,
    orgId: env.OMNARA_ORG_ID!,
    projectId: env.OMNARA_PROJECT_ID!,
    apiUrl: env.OMNARA_API_URL || undefined,
    config: agentConfig({
      providerConfig: env.GUIDE_MODEL_PROVIDER_CONFIG || 'omnara-openrouter',
      name: env.GUIDE_MODEL || 'anthropic/claude-sonnet-5.5',
    }),
    doMode: env.GUIDE_SHOW_ONLY !== 'true',
    profilePrefix: 'Acme demo',
    sessionSecret: env.GUIDE_SESSION_SECRET || undefined,
    async getUser(req): Promise<GuideUser | null> {
      const id = await visitorId(req)
      if (!id) return null
      return {
        id: `visitor:${id}`,
        displayName: 'Demo visitor',
        context: 'Admin of the "Acme demo" workspace, an anonymous visitor trying the demo.',
      }
    },
  })
  app.all('/api/guide/*', (c) => guide.GET(c.req.raw))
  return app
}

// Cloudflare Workers entry point. Static files in dist/ are served by Workers assets;
// requests under /api/ come here first (see wrangler.jsonc).
let cached: { env: DemoEnv; app: Hono } | undefined

export default {
  fetch(request: Request, env: DemoEnv) {
    if (!cached || cached.env !== env) cached = { env, app: createDemoApp(env) }
    return cached.app.fetch(request)
  },
}
