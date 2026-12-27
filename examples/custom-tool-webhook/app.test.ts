import assert from 'node:assert/strict'
import { createHmac } from 'node:crypto'
import { test } from 'node:test'

import { createOmnaraClient } from '@omnara/sdk'

import entrypoint, { createWebhookApp } from './app.js'

const secret = Buffer.alloc(32, 7).toString('base64')
const agentID = 'agt_5n6a2bfgik7mv4qtrwz3jehcyd'
const toolCallID = 'tcl_5n6a2bfgik7mv4qtrwz3jehcyd'
const input = { text: 'hello 🌍' }
const payload = {
  event: 'tool_call_update',
  data: {
    org_id: 'org_5n6a2bfgik7mv4qtrwz3jehcyd',
    project_id: 'proj_5n6a2bfgik7mv4qtrwz3jehcyd',
    agent_profile_id: null,
    parent_agent_id: null,
    root_agent_id: agentID,
    agent_id: agentID,
    tool_call_id: toolCallID,
    state: 'ready',
    name: 'text_length',
    input,
  },
}
const result = {
  outcome: 'succeeded',
  content_blocks: [{ type: 'structured_data', value: { length: 7 } }],
}

function readyCall() {
  return {
    id: toolCallID,
    agent_id: agentID,
    turn_id: 'trn_5n6a2bfgik7mv4qtrwz3jehcyd',
    provider_call_id: 'call_1',
    name: 'text_length',
    input,
    type: 'custom',
    caller: 'model',
    state: 'ready',
    created_at: new Date().toISOString(),
  }
}

function accepted() {
  return Response.json(
    {
      tool_call: { ...readyCall(), state: 'completed', outcome: 'succeeded' },
      tool_result: {
        ...result,
        event_id: 'evt_5n6a2bfgik7mv4qtrwz3jehcyd',
        agent_id: agentID,
        tool_call_id: toolCallID,
        created_at: new Date().toISOString(),
      },
    },
    { status: 201 },
  )
}

function receiver(apiFetch: typeof fetch) {
  const { app } = createWebhookApp({
    client: createOmnaraClient({
      baseUrl: 'https://api.example.com/v1',
      fetch: apiFetch,
      maxRetries: 0,
    }),
    orgID: 'org_5n6a2bfgik7mv4qtrwz3jehcyd',
    projectID: 'proj_5n6a2bfgik7mv4qtrwz3jehcyd',
    signingSecret: secret,
  })
  return async (body: unknown = payload, valid = true, age = 0) => {
    const raw = JSON.stringify(body)
    const timestamp = String(Math.floor(Date.now() / 1000) - age)
    const signature = createHmac('sha256', Buffer.from(secret, 'base64'))
      .update(`delivery-id.${timestamp}.${raw}`)
      .digest('base64')
    return app.request('/webhook', {
      method: 'POST',
      body: raw,
      headers: {
        'webhook-id': 'delivery-id',
        'webhook-timestamp': timestamp,
        'webhook-signature': valid ? `v1,${signature}` : 'v1,invalid',
      },
    })
  }
}

test(
  'rejects bad signatures and invalid payloads before calling the API',
  { timeout: 5000 },
  async () => {
    const post = receiver(async () => {
      throw new Error('API must not be called')
    })
    assert.equal((await post(payload, false)).status, 400)
    assert.equal((await post(payload, true, 600)).status, 400)
    assert.equal((await post({ event: 'tool_call_update', data: {} })).status, 400)
    assert.equal((await post({ event: 'unknown', data: {} })).status, 204)
  },
)

test('submits the result before acknowledging the webhook', { timeout: 5000 }, async () => {
  const submitted: unknown[] = []
  const post = receiver(async (url, init) => {
    const request = new Request(url, init)
    if (request.method === 'GET') return Response.json(readyCall())
    submitted.push(await request.json())
    return accepted()
  })
  assert.equal((await post()).status, 204)
  assert.deepEqual(submitted, [result])
})

test(
  'fails the webhook when the result is not delivered, so the redelivery submits it',
  { timeout: 5000 },
  async (context) => {
    const errors: unknown[][] = []
    context.mock.method(console, 'error', (...args: unknown[]) => {
      errors.push(args)
    })
    let submissions = 0
    const post = receiver(async (url, init) => {
      const request = new Request(url, init)
      if (request.method === 'GET') return Response.json(readyCall())
      submissions++
      assert.deepEqual(await request.json(), result)
      return submissions === 1
        ? Response.json({ code: 'service_unavailable', error: 'try again' }, { status: 503 })
        : accepted()
    })
    assert.equal((await post()).status, 500)
    assert.equal(errors.length, 1)
    assert.equal(errors[0]?.length, 1)
    assert.match(String(errors[0]?.[0]), /Omnara will redeliver/)
    assert.match(String(errors[0]?.[0]), /HTTP 503 \(service_unavailable\)/)
    assert.doesNotMatch(String(errors[0]?.[0]), /length/)
    assert.equal((await post()).status, 204)
    assert.equal(submissions, 2)
  },
)

test(
  'acknowledges a permanent payload rejection, since a redelivery cannot fix it',
  { timeout: 5000 },
  async (context) => {
    const errors: unknown[][] = []
    context.mock.method(console, 'error', (...args: unknown[]) => {
      errors.push(args)
    })
    let submissions = 0
    const post = receiver(async (url, init) => {
      const request = new Request(url, init)
      if (request.method === 'GET') return Response.json(readyCall())
      submissions++
      return Response.json(
        { code: 'request_too_large', error: 'payload rejected' },
        { status: 413 },
      )
    })
    assert.equal((await post()).status, 204)
    assert.equal(submissions, 1)
    assert.equal(errors.length, 1)
    assert.match(String(errors[0]?.[0]), /submit a corrected or explicit failed result/)
  },
)

test('treats a result another delivery already submitted as done', { timeout: 5000 }, async () => {
  const post = receiver(async (url, init) => {
    const request = new Request(url, init)
    if (request.method === 'GET') return Response.json(readyCall())
    return Response.json(
      { code: 'tool_call_already_completed', error: 'custom tool call is already completed' },
      { status: 409 },
    )
  })
  assert.equal((await post()).status, 204)
})

test('a recovery pass submits results for calls that are still ready', { timeout: 5000 }, async () => {
  const submitted: string[] = []
  const { recover } = createWebhookApp({
    client: createOmnaraClient({
      baseUrl: 'https://api.example.com/v1',
      maxRetries: 0,
      fetch: async (url, init) => {
        const request = new Request(url, init)
        const path = new URL(request.url).pathname
        if (request.method === 'GET' && path.endsWith('/tool-calls'))
          return Response.json({ data: [readyCall()], next_cursor: null })
        if (request.method === 'GET') return Response.json(readyCall())
        assert.deepEqual(await request.json(), result)
        submitted.push(path)
        return accepted()
      },
    }),
    orgID: 'org_5n6a2bfgik7mv4qtrwz3jehcyd',
    projectID: 'proj_5n6a2bfgik7mv4qtrwz3jehcyd',
    signingSecret: secret,
  })
  await recover()
  assert.equal(submitted.length, 1)
  assert.match(submitted[0] ?? '', new RegExp(`/tool-calls/${toolCallID}/result$`))
})

function signedRequest(url: string, body: unknown) {
  const raw = JSON.stringify(body)
  const timestamp = String(Math.floor(Date.now() / 1000))
  const signature = createHmac('sha256', Buffer.from(secret, 'base64'))
    .update(`delivery-id.${timestamp}.${raw}`)
    .digest('base64')
  return new Request(url, {
    method: 'POST',
    body: raw,
    headers: {
      'webhook-id': 'delivery-id',
      'webhook-timestamp': timestamp,
      'webhook-signature': `v1,${signature}`,
    },
  })
}

test(
  'reads process.env on Vercel and starts recovery only after signed webhooks',
  { timeout: 5000 },
  async (context) => {
    context.mock.method(console, 'error', () => {})
    Object.assign(process.env, {
      OMNARA_API_KEY: 'omnara_pat_v1_test',
      OMNARA_ORG_ID: 'org_5n6a2bfgik7mv4qtrwz3jehcyd',
      OMNARA_PROJECT_ID: 'proj_5n6a2bfgik7mv4qtrwz3jehcyd',
      OMNARA_API_URL: 'http://127.0.0.1:9/v1',
      WEBHOOK_SIGNING_SECRET: secret,
    })
    const waited: Promise<unknown>[] = []
    const vercel = { waitUntil: (promise: Promise<unknown>) => waited.push(promise) }
    const url = 'https://example.vercel.app/webhook'

    // 400 means the signature check ran with the secret from process.env.
    const unsigned = await entrypoint.fetch(new Request(url, { method: 'POST', body: '{}' }), vercel)
    assert.equal(unsigned.status, 400)
    assert.equal((await entrypoint.fetch(new Request('https://example.vercel.app/'), vercel)).status, 404)
    assert.equal(waited.length, 0)

    // The API is unreachable, so the result isn't delivered: 500, and a recovery pass starts.
    assert.equal((await entrypoint.fetch(signedRequest(url, payload), vercel)).status, 500)
    assert.equal(waited.length, 1)
    await Promise.all(waited)

    // A second webhook within the minute starts no pass; the cron runs one anyway.
    assert.equal((await entrypoint.fetch(signedRequest(url, payload), vercel)).status, 500)
    assert.equal(waited.length, 1)
    const cron: Promise<unknown>[] = []
    entrypoint.scheduled({}, {}, { waitUntil: (promise) => cron.push(promise) })
    assert.equal(cron.length, 1)
    await Promise.all(cron)
  },
)
