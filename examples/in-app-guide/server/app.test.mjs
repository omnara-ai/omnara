import assert from 'node:assert/strict'
import { after, before, test } from 'node:test'

import { createServer } from 'vite'

const VALID_SECRET = '0123456789abcdef0123456789abcdef'
const VALID_ENV = {
  OMNARA_API_KEY: 'omnara_test_key',
  OMNARA_ORG_ID: 'org_test',
  OMNARA_PROJECT_ID: 'proj_test',
  GUIDE_SESSION_SECRET: VALID_SECRET,
}

let vite
let createDemoApp
let worker
let agentConfig

before(async () => {
  vite = await createServer({
    root: process.cwd(),
    logLevel: 'silent',
    server: { middlewareMode: true },
    appType: 'custom',
  })
  const appMod = await vite.ssrLoadModule('/server/app.ts')
  const configMod = await vite.ssrLoadModule('/server/agent-config.ts')
  createDemoApp = appMod.createDemoApp
  worker = appMod.default
  agentConfig = configMod.agentConfig
})

after(async () => {
  await vite?.close()
})

test('rejects missing, placeholder, or short GUIDE_SESSION_SECRET', async () => {
  for (const bad of [undefined, '', 'REPLACE_ME', 'too-short']) {
    const app = createDemoApp({ ...VALID_ENV, GUIDE_SESSION_SECRET: bad })
    const me = await app.fetch(new Request('https://demo.test/api/me', { method: 'POST' }))
    assert.equal(me.status, 200)
    assert.deepEqual(await me.json(), { configured: false, missing: ['GUIDE_SESSION_SECRET'] })

    const guide = await app.fetch(new Request('https://demo.test/api/guide/conversations'))
    assert.equal(guide.status, 503)
  }
})

test('issues a signed cookie, honors GUIDE_SHOW_ONLY, and rejects unauthenticated guide requests', async () => {
  const app = createDemoApp({ ...VALID_ENV, GUIDE_SHOW_ONLY: 'true' })
  const me = await app.fetch(new Request('https://demo.test/api/me', { method: 'POST' }))
  assert.equal(me.status, 200)
  assert.deepEqual(await me.json(), { configured: true, showOnly: true })
  const cookie = me.headers.get('set-cookie') ?? ''
  assert.match(cookie, /acme_demo_visitor=/)
  assert.match(cookie, /HttpOnly/)
  assert.match(cookie, /Secure/)

  const unauth = await app.fetch(new Request('https://demo.test/api/guide/conversations'))
  assert.equal(unauth.status, 401)
})

test('blocks cross-origin POST requests and oversized bodies', async () => {
  const app = createDemoApp(VALID_ENV)

  const badOrigin = await app.fetch(
    new Request('https://demo.test/api/me', {
      method: 'POST',
      headers: { origin: 'https://evil.test' },
    }),
  )
  assert.equal(badOrigin.status, 403)

  const badFetchSite = await app.fetch(
    new Request('https://demo.test/api/me', {
      method: 'POST',
      headers: { 'sec-fetch-site': 'cross-site' },
    }),
  )
  assert.equal(badFetchSite.status, 403)

  const oversized = await app.fetch(
    new Request('https://demo.test/api/guide/message', {
      method: 'POST',
      headers: { origin: 'https://demo.test', 'content-type': 'application/json' },
      body: 'x'.repeat(300 * 1024),
    }),
  )
  assert.equal(oversized.status, 413)
})

test('rebuilds worker app when bindings change', async () => {
  const first = await worker.fetch(new Request('https://demo.test/api/me', { method: 'POST' }), VALID_ENV)
  assert.deepEqual(await first.json(), { configured: true, showOnly: false })

  const second = await worker.fetch(
    new Request('https://demo.test/api/me', { method: 'POST' }),
    { ...VALID_ENV, GUIDE_SHOW_ONLY: 'true' },
  )
  assert.deepEqual(await second.json(), { configured: true, showOnly: true })
})

test('quotes model provider and name as YAML strings', () => {
  const yaml = agentConfig({ providerConfig: 'Team #1: prod', name: 'org/model: v1 #beta' })
  assert.match(yaml, /provider_config: "Team #1: prod"/)
  assert.match(yaml, /name: "org\/model: v1 #beta"/)
})
