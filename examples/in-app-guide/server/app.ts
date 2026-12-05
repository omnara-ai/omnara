import { Hono } from 'hono'
import { bodyLimit } from 'hono/body-limit'

import { createGuideHandler, type GuideUser } from '../guide/server.js'
import { agentConfig } from './agent-config.js'

export type DemoEnv = Record<string, string | undefined>

const REQUIRED = ['OMNARA_API_KEY', 'OMNARA_ORG_ID', 'OMNARA_PROJECT_ID', 'GUIDE_SESSION_SECRET'] as const
const COOKIE = 'acme_demo_visitor'
const VISITOR_ID = /^[0-9a-f-]{36}$/

function validSecret(value: string | undefined): value is string {
  const trimmed = value?.trim()
  return Boolean(trimmed && trimmed.length >= 32 && trimmed !== 'REPLACE_ME')
}

export function createDemoApp(env: DemoEnv) {
  const app = new Hono()
  const missing = REQUIRED.filter((name) =>
    name === 'GUIDE_SESSION_SECRET' ? !validSecret(env[name]) : !env[name]?.trim(),
  )

  app.use('/api/*', bodyLimit({ maxSize: 256 * 1024 }))
  app.use('/api/*', async (c, next) => {
    if (c.req.method === 'POST') {
      const origin = c.req.header('origin')
      const fetchSite = c.req.header('sec-fetch-site')
      if (origin) {
        if (origin !== new URL(c.req.url).origin) return c.json({ error: 'forbidden' }, 403)
      } else if (fetchSite && fetchSite !== 'same-origin' && fetchSite !== 'none') {
        return c.json({ error: 'forbidden' }, 403)
      }
    }
    return next()
  })

  const secret = env.GUIDE_SESSION_SECRET ?? ''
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
    sessionSecret: env.GUIDE_SESSION_SECRET!,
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

let cached: { key: string; app: Hono } | undefined

export default {
  fetch(request: Request, env: DemoEnv) {
    const key = JSON.stringify([
      env.OMNARA_API_KEY,
      env.OMNARA_ORG_ID,
      env.OMNARA_PROJECT_ID,
      env.GUIDE_SESSION_SECRET,
      env.GUIDE_MODEL_PROVIDER_CONFIG,
      env.GUIDE_MODEL,
      env.GUIDE_SHOW_ONLY,
      env.OMNARA_API_URL,
    ])
    if (!cached || cached.key !== key) cached = { key, app: createDemoApp(env) }
    return cached.app.fetch(request)
  },
}
