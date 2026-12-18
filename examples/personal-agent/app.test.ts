import assert from 'node:assert/strict'
import { createHmac } from 'node:crypto'
import { test } from 'node:test'

import { type AgentInteraction, createOmnaraClient } from '@omnara/sdk'

import entrypoint, { createPersonalAgentApp, type R2BucketLike } from './app.js'
import { parseInteractionButtonID, validateSendUserMessage } from './rcs.js'
import {
  createTwilioClient,
  normalizePhoneNumber,
  samePhoneNumber,
  verifyTwilioSignature,
} from './twilio.js'

const secret = Buffer.alloc(32, 7).toString('base64')
const twilioToken = 'twilio-auth-token'
const orgID = 'org_5n6a2bfgik7mv4qtrwz3jehcyd'
const projectID = 'proj_5n6a2bfgik7mv4qtrwz3jehcyd'
const agentID = 'agt_5n6a2bfgik7mv4qtrwz3jehcyd'
const otherAgentID = 'agt_7777777777777777777777777a'
const toolCallID = 'tcl_5n6a2bfgik7mv4qtrwz3jehcyd'
const askCallID = 'tcl_6n6a2bfgik7mv4qtrwz3jehcyd'
const interactionID = 'int_5n6a2bfgik7mv4qtrwz3jehcyd'
const userPhone = '+14155550123'
const agentPath = `/v1/orgs/${orgID}/projects/${projectID}/agents/${agentID}`
const now = new Date().toISOString()

interface Recorded {
  host: string
  method: string
  path: string
  headers: Headers
  json?: any
  form?: URLSearchParams
}

function readyCall(input: unknown, id = toolCallID, createdAt = now) {
  return {
    id,
    agent_id: agentID,
    turn_id: 'trn_5n6a2bfgik7mv4qtrwz3jehcyd',
    provider_call_id: 'call_1',
    name: 'send_user_message',
    input,
    type: 'custom',
    caller: 'model',
    state: 'ready',
    created_at: createdAt,
  }
}

function interaction(overrides: Partial<AgentInteraction> = {}): AgentInteraction {
  return {
    id: interactionID,
    org_id: orgID,
    project_id: projectID,
    agent_id: agentID,
    tool_call_id: askCallID,
    interaction_kind: 'question',
    state: 'open',
    request: {
      title: 'Dinner tonight?',
      questions: [
        { prompt: 'Where should we eat?', options: [{ label: 'Tacos' }, { label: 'Sushi' }] },
      ],
    },
    created_at: now,
    ...overrides,
  }
}

type Override = (request: Recorded) => Response | Promise<Response> | undefined

function setup(
  config: {
    override?: Override
    attributeActor?: boolean
    rcsSenderId?: string
    mediaBucket?: R2BucketLike
    mediaPublicBaseURL?: string
    inboundMaxRetries?: number
    input?: unknown
    readyCalls?: unknown[]
    interactions?: AgentInteraction[]
    agentActivityState?: () => 'running' | 'idle' | 'waiting_on_interaction' | 'archived'
  } = {},
) {
  const requests: Recorded[] = []
  let sids = 0
  const fetch: typeof globalThis.fetch = async (url, init) => {
    const request = new Request(url, init)
    const { host, pathname } = new URL(request.url)
    const text = request.method === 'GET' ? '' : await request.text()
    const contentType = request.headers.get('content-type') ?? ''
    const recorded: Recorded = {
      host,
      method: request.method,
      path: pathname,
      headers: request.headers,
      ...(contentType.includes('json') && text ? { json: JSON.parse(text) } : {}),
      ...(contentType.includes('form') ? { form: new URLSearchParams(text) } : {}),
    }
    requests.push(recorded)
    const overridden = await config.override?.(recorded)
    if (overridden) return overridden
    if (host === 'content.twilio.com') return Response.json({ sid: `HX${++sids}` }, { status: 201 })
    if (host === 'api.twilio.com') return Response.json({ sid: `SM${++sids}` }, { status: 201 })
    if (host === 'messaging.twilio.com') return Response.json({ success: true })
    if (pathname === agentPath && request.method === 'GET')
      return Response.json({
        agent: {
          id: agentID,
          org_id: orgID,
          project_id: projectID,
          state: 'active',
          name: 'Personal Assistant',
          activity: {
            state: config.agentActivityState?.() ?? 'idle',
            last_activity_at: now,
            open_interactions: { question_count: 0, permission_request_count: 0 },
            running_processes: { count: 0, process_ids: [] },
            working_subagents: { count: 0, agent_ids: [] },
          },
          created_at: now,
          updated_at: now,
        },
        machine_ids: [],
        mcp_connections: [],
      })
    if (pathname === `${agentPath}/tool-calls`)
      return Response.json({ data: config.readyCalls ?? [], next_cursor: null })
    if (
      pathname === `${agentPath}/tool-calls/${toolCallID}` ||
      pathname === `${agentPath}/tool-calls/${askCallID}`
    )
      return Response.json(
        readyCall(config.input, pathname.endsWith(toolCallID) ? toolCallID : askCallID),
      )
    if (pathname.endsWith('/result')) {
      const id = pathname.split('/').at(-2) as string
      return Response.json(
        {
          tool_call: {
            ...readyCall(config.input, id),
            state: 'completed',
            outcome: recorded.json.outcome,
          },
          tool_result: {
            ...recorded.json,
            event_id: 'evt_5n6a2bfgik7mv4qtrwz3jehcyd',
            agent_id: agentID,
            tool_call_id: id,
            created_at: now,
          },
        },
        { status: 201 },
      )
    }
    if (pathname === `${agentPath}/interactions`)
      return Response.json({ data: config.interactions ?? [], next_cursor: null })
    if (pathname.endsWith('/resolve'))
      return Response.json({
        ...interaction(),
        state: 'resolved',
        resolution: recorded.json,
        resolved_at: now,
      })
    if (pathname === `${agentPath}/inputs`)
      return Response.json(
        {
          agent_input: {
            id: 'ain_5n6a2bfgik7mv4qtrwz3jehcyd',
            agent_id: agentID,
            state: 'received',
            delivery_mode: 'steering',
            input_kind: 'content',
            queued_at: now,
          },
        },
        { status: 201 },
      )
    throw new Error(`unexpected request ${request.method} ${request.url}`)
  }

  const { app, recover } = createPersonalAgentApp({
    client: createOmnaraClient({ baseUrl: 'https://api.example.com/v1', fetch, maxRetries: 0 }),
    inboundClient: createOmnaraClient({
      baseUrl: 'https://api.example.com/v1',
      fetch,
      maxRetries: config.inboundMaxRetries ?? 0,
    }),
    orgID,
    projectID,
    agentID,
    signingSecret: secret,
    attributeActor: config.attributeActor ?? false,
    twilio: createTwilioClient({ accountSid: 'AC123', authToken: twilioToken, fetch }),
    twilioAccountSid: 'AC123',
    twilioAuthToken: twilioToken,
    rcsSenderId: config.rcsSenderId ?? 'rcs:my_agent',
    mediaBucket: config.mediaBucket,
    mediaPublicBaseURL: config.mediaPublicBaseURL,
    userPhone,
  })

  async function webhook(body: unknown, valid = true, age = 0) {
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

  async function inbound(fields: Record<string, string>, signature: string | null = sign(fields)) {
    return app.request('/twilio/inbound', {
      method: 'POST',
      body: new URLSearchParams(fields),
      headers: {
        'Content-Type': 'application/x-www-form-urlencoded',
        ...(signature === null ? {} : { 'X-Twilio-Signature': signature }),
      },
    })
  }

  const twilio = () => requests.filter((request) => request.host.endsWith('twilio.com'))
  const omnara = () => requests.filter((request) => request.host === 'api.example.com')
  const content = () => twilio().filter((request) => request.host === 'content.twilio.com')
  const messages = () => twilio().filter((request) => request.path.endsWith('/Messages.json'))
  const results = () => omnara().filter((request) => request.path.endsWith('/result'))
  const renderedContent = (index = 0) => {
    const created = content()[index]
    const message = messages().filter((m) => m.form?.get('ContentSid'))[index]
    const vars = JSON.parse(message?.form?.get('ContentVariables') ?? '{}') as Record<
      string,
      string
    >
    const substitute = (value: unknown): any => {
      if (typeof value === 'string') {
        return value.replaceAll(/\{\{(\d+)\}\}/g, (_, key: string) => vars[key] ?? `{{${key}}}`)
      }
      if (Array.isArray(value)) return value.map(substitute)
      if (value && typeof value === 'object') {
        return Object.fromEntries(
          Object.entries(value as Record<string, unknown>).map(([k, v]) => [k, substitute(v)]),
        )
      }
      return value
    }
    return substitute(created?.json.types)
  }
  return {
    app,
    recover,
    requests,
    webhook,
    inbound,
    twilio,
    omnara,
    content,
    messages,
    results,
    renderedContent,
  }
}

function sign(fields: Record<string, string>, url = 'http://localhost/twilio/inbound') {
  const data =
    url +
    Object.keys(fields)
      .sort()
      .map((key) => key + fields[key])
      .join('')
  return createHmac('sha1', twilioToken).update(data).digest('base64')
}

function toolCallUpdate(input: unknown, agent = agentID) {
  return {
    event: 'tool_call_update',
    data: {
      org_id: orgID,
      project_id: projectID,
      agent_profile_id: null,
      parent_agent_id: null,
      root_agent_id: agent,
      agent_id: agent,
      tool_call_id: toolCallID,
      state: 'ready',
      name: 'send_user_message',
      input,
    },
  }
}

function interactionUpdate(state: 'open' | 'resolved' | 'canceled' = 'open') {
  return {
    event: 'tool_call_update',
    data: {
      org_id: orgID,
      project_id: projectID,
      agent_profile_id: null,
      parent_agent_id: null,
      root_agent_id: agentID,
      agent_id: agentID,
      tool_call_id: askCallID,
      state: 'running',
      interaction_update: { id: interactionID, interaction_kind: 'question', state },
    },
  }
}

const inboundMessage = (extra: Record<string, string> = {}) => ({
  MessageSid: 'SM00000000000000000000000000000001',
  AccountSid: 'AC123',
  From: `rcs:${userPhone}`,
  To: 'rcs:my_agent',
  Body: 'Remind me to call mom at 6',
  NumMedia: '0',
  ...extra,
})

async function sendTool(input: unknown) {
  const harness = setup({ input })
  const response = await harness.webhook(toolCallUpdate(input))
  assert.equal(response.status, 204)
  const [result] = harness.results()
  assert.ok(result, 'a result was submitted')
  return { ...harness, result: result.json }
}

test('rejects bad Omnara signatures and invalid payloads before calling any API', async () => {
  const harness = setup({ override: () => assert.fail('no API calls expected') })
  assert.equal(
    (await harness.webhook(toolCallUpdate({ kind: 'text', text: 'hi' }), false)).status,
    400,
  )
  assert.equal(
    (await harness.webhook(toolCallUpdate({ kind: 'text', text: 'hi' }), true, 600)).status,
    400,
  )
  assert.equal((await harness.webhook({ event: 'tool_call_update', data: {} })).status, 400)
  assert.equal((await harness.webhook({ event: 'unknown', data: {} })).status, 204)
})

test('ignores tool-call updates from other agents', async () => {
  const harness = setup({ override: () => assert.fail('no API calls expected') })
  assert.equal(
    (await harness.webhook(toolCallUpdate({ kind: 'text', text: 'hi' }, otherAgentID))).status,
    204,
  )
  assert.equal(harness.requests.length, 0)
})

test('sends multiple messages sequentially in one send_user_message call and validates atomically', async () => {
  const { messages, content, result } = await sendTool({
    messages: [
      { kind: 'text', text: 'First bubble' },
      {
        kind: 'card',
        card: {
          title: 'Second bubble',
          body: 'With a button',
          actions: [{ type: 'quick_reply', title: 'Got it', id: 'ok' }],
        },
      },
      { kind: 'text', text: 'Third bubble' },
    ],
  })
  assert.equal(result.outcome, 'succeeded')
  assert.equal(
    result.content_blocks[0].text,
    "Sent 3 messages in order to the user's phone (SM2, SM3, SM4).",
  )
  assert.equal(content().length, 1)
  assert.deepEqual(
    messages().map((m) => m.form?.get('Body') ?? m.form?.get('ContentSid')),
    ['First bubble', 'HX1', 'Third bubble'],
  )

  // If any message in the batch fails validation, nothing is sent to Twilio.
  const bad = await sendTool({
    messages: [
      { kind: 'text', text: 'Valid first message' },
      { kind: 'text', text: 'Invalid second', actions: [{ type: 'quick_reply', title: 'x'.repeat(25) }] },
    ],
  })
  assert.equal(bad.twilio().length, 0)
  assert.equal(bad.result.outcome, 'failed')
  assert.match(
    bad.result.content_blocks[0].text,
    /messages\[1\]\.actions\[0\]\.title: must be at most 20 characters/,
  )
})

test('sends plain text through the Messages API directly over RCS', async () => {
  const { messages, content, result } = await sendTool({
    kind: 'text',
    text: 'Hello from your assistant',
  })
  assert.equal(content().length, 0)
  const [message] = messages()
  assert.equal(message?.headers.get('authorization'), `Basic ${btoa(`AC123:${twilioToken}`)}`)
  assert.equal(message?.path, '/2010-04-01/Accounts/AC123/Messages.json')
  assert.deepEqual(Object.fromEntries(message?.form ?? []), {
    From: 'rcs:my_agent',
    To: `rcs:${userPhone}`,
    Body: 'Hello from your assistant',
  })
  assert.equal(result.outcome, 'succeeded')
  assert.equal(result.content_blocks[0].text, "Sent a text message to the user's phone (SM1).")
})

test('awaits Twilio sends before submitting results and reports partial failures accurately', async (context) => {
  context.mock.method(console, 'error', () => {})
  const input = {
    messages: [
      { kind: 'text', text: 'First bubble' },
      { kind: 'text', text: 'Second bubble' },
      { kind: 'text', text: 'Third bubble' },
    ],
  }
  let sendCount = 0
  const harness = setup({
    input,
    override: (request) => {
      if (request.path.endsWith('/Messages.json')) {
        sendCount++
        if (sendCount === 2) {
          return Response.json({ message: 'Queue overflow', code: 30001 }, { status: 429 })
        }
      }
      return undefined
    },
  })
  assert.equal((await harness.webhook(toolCallUpdate(input))).status, 204)
  assert.equal(harness.messages().length, 2)
  assert.equal(harness.results().length, 1)
  const [result] = harness.results()
  assert.equal(result?.json.outcome, 'failed')
  assert.match(
    result?.json.content_blocks[0].text,
    /Sent 1 of 3 messages \(SM1\) before Twilio failed on message 2 \(Twilio HTTP 429: Queue overflow\)/,
  )
  // Result submission must happen strictly after Twilio sends finish.
  const lastTwilioIndex = harness.requests.findLastIndex((r) => r.path.endsWith('/Messages.json'))
  const resultIndex = harness.requests.findIndex((r) => r.path.endsWith('/result'))
  assert.ok(resultIndex > lastTwilioIndex)
})

test('sends text with suggestion chips as a twilio/card using ContentVariables', async () => {
  const { content, messages, renderedContent } = await sendTool({
    kind: 'text',
    text: 'Want me to book it?',
    actions: [
      { type: 'quick_reply', title: 'Yes', id: 'book_yes' },
      { type: 'quick_reply', title: 'No', chip_list: true },
    ],
  })
  const [created] = content()
  assert.equal(created?.path, '/v1/Content')
  assert.equal(created?.json.language, 'en')
  // Private message text must not be stored directly in the Content API template.
  assert.ok(!JSON.stringify(created?.json).includes('Want me to book it?'))
  assert.deepEqual(renderedContent(0), {
    'twilio/card': {
      body: 'Want me to book it?',
      actions: [
        { type: 'QUICK_REPLY', title: 'Yes', id: 'msg:book_yes' },
        { type: 'QUICK_REPLY', title: 'No', id: 'msg:No', chip_list: true },
      ],
    },
  })
  assert.equal(messages()[0]?.form?.get('ContentSid'), 'HX1')
  assert.equal(messages()[0]?.form?.get('Body'), null)
})

test('sends media with and without a caption or actions, auto-splitting PDFs and audio', async () => {
  const bare = await sendTool({ kind: 'media', media_url: 'https://example.com/a.jpg' })
  assert.deepEqual(bare.messages()[0]?.form?.getAll('MediaUrl'), ['https://example.com/a.jpg'])
  assert.equal(bare.messages()[0]?.form?.get('Body'), null)

  // Image + caption stays one combined message.
  const captionedImage = await sendTool({
    kind: 'media',
    media_url: 'https://example.com/photo.png',
    text: 'Check this out',
  })
  assert.equal(captionedImage.messages().length, 1)
  assert.equal(captionedImage.messages()[0]?.form?.get('Body'), 'Check this out')
  assert.deepEqual(captionedImage.messages()[0]?.form?.getAll('MediaUrl'), [
    'https://example.com/photo.png',
  ])
  assert.equal(captionedImage.content().length, 0)

  // PDF + caption auto-splits into bare PDF first, then plain text caption.
  const captionedPdf = await sendTool({
    kind: 'media',
    media_url: 'https://example.com/a.pdf',
    text: 'Your boarding pass',
  })
  assert.equal(captionedPdf.messages().length, 2)
  assert.deepEqual(captionedPdf.messages()[0]?.form?.getAll('MediaUrl'), [
    'https://example.com/a.pdf',
  ])
  assert.equal(captionedPdf.messages()[0]?.form?.get('Body'), null)
  assert.equal(captionedPdf.messages()[1]?.form?.get('Body'), 'Your boarding pass')
  assert.equal(captionedPdf.messages()[1]?.form?.get('MediaUrl'), null)
  assert.equal(captionedPdf.content().length, 0)

  // PDF + caption + actions auto-splits into bare PDF first, then a chip-list card.
  const pdfWithButtons = await sendTool({
    kind: 'media',
    media_url: 'https://example.com/report.pdf',
    text: 'Quarterly summary',
    actions: [{ type: 'quick_reply', title: 'Looks good', id: 'ok' }],
  })
  assert.equal(pdfWithButtons.messages().length, 2)
  assert.deepEqual(pdfWithButtons.messages()[0]?.form?.getAll('MediaUrl'), [
    'https://example.com/report.pdf',
  ])
  assert.equal(pdfWithButtons.messages()[0]?.form?.get('Body'), null)
  assert.equal(pdfWithButtons.messages()[1]?.form?.get('ContentSid'), 'HX1')
  assert.deepEqual(pdfWithButtons.renderedContent(0), {
    'twilio/card': {
      body: 'Quarterly summary',
      actions: [{ type: 'QUICK_REPLY', title: 'Looks good', id: 'msg:ok' }],
    },
  })

  // Non-image/video URLs are rejected on cards and carousels.
  const pdfCard = await sendTool({
    kind: 'card',
    card: { title: 'Report', body: 'Attached', media_url: 'https://example.com/report.pdf' },
  })
  assert.equal(pdfCard.twilio().length, 0)
  assert.equal(pdfCard.result.outcome, 'failed')
  assert.match(
    pdfCard.result.content_blocks[0].text,
    /card\.media_url: must be a JPEG\/PNG\/GIF image or MP4\/MPEG\/WebM video URL/,
  )

  const pdfCarousel = await sendTool({
    kind: 'carousel',
    carousel: {
      cards: [
        {
          title: 'A',
          body: 'Doc A',
          media_url: 'https://example.com/a.pdf',
          actions: [{ type: 'quick_reply', title: 'Pick' }],
        },
        {
          title: 'B',
          body: 'Img B',
          media_url: 'https://example.com/b.jpg',
          actions: [{ type: 'quick_reply', title: 'Pick' }],
        },
      ],
    },
  })
  assert.equal(pdfCarousel.twilio().length, 0)
  assert.equal(pdfCarousel.result.outcome, 'failed')
  assert.match(
    pdfCarousel.result.content_blocks[0].text,
    /carousel\.cards\[0\]\.media_url: must be a JPEG\/PNG\/GIF image or MP4\/MPEG\/WebM video URL/,
  )

  const rich = await sendTool({
    kind: 'media',
    media_url: 'https://example.com/a.jpg',
    text: 'Like it?',
    actions: [{ type: 'quick_reply', title: 'Love it' }],
  })
  assert.deepEqual(rich.renderedContent(0), {
    'twilio/card': {
      body: 'Like it?',
      media: ['https://example.com/a.jpg'],
      actions: [{ type: 'QUICK_REPLY', title: 'Love it', id: 'msg:Love it' }],
    },
  })
})

test('maps a rich card with every iOS action type', async () => {
  const { content, renderedContent, result } = await sendTool({
    kind: 'card',
    card: {
      title: 'Dinner at Nopa',
      body: 'Tonight 7:30 PM, party of 2',
      media_url: 'https://example.com/nopa.jpg',
      orientation: 'HORIZONTAL',
      thumbnail_alignment: 'RIGHT',
      actions: [
        { type: 'quick_reply', title: 'Confirm', id: 'confirm', chip_list: false },
        { type: 'url', title: 'Menu', url: 'https://nopa.com/menu' },
        { type: 'phone_number', title: 'Call', phone: '+14155550199' },
        {
          type: 'view_location',
          title: 'Directions',
          latitude: 37.77,
          longitude: -122.43,
          label: 'Nopa',
        },
        { type: 'request_location', title: 'Share location', id: 'loc' },
        {
          type: 'calendar_event',
          title: 'Add to calendar',
          event_title: 'Dinner at Nopa',
          event_description: 'Party of 2',
          start_time: '2026-12-08T19:30:00-08:00',
          end_time: '2026-12-08T21:00:00-08:00',
          fallback_url: 'https://nopa.com',
        },
      ],
    },
  })
  assert.equal(result.outcome, 'succeeded')
  // Private card text and coordinates live in ContentVariables, while non-root button URLs stay literal.
  assert.ok(!JSON.stringify(content()[0]?.json).includes('Dinner at Nopa'))
  assert.ok(!JSON.stringify(content()[0]?.json).includes('Tonight 7:30 PM'))
  assert.equal(
    content()[0]?.json.types['twilio/card'].actions[1].url,
    'https://nopa.com/menu',
  )
  const card = renderedContent(0)['twilio/card']
  assert.deepEqual(card, {
    title: 'Dinner at Nopa',
    body: 'Tonight 7:30 PM, party of 2',
    media: ['https://example.com/nopa.jpg'],
    orientation: 'HORIZONTAL',
    thumbnailImageAlignment: 'RIGHT',
    actions: [
      { type: 'QUICK_REPLY', title: 'Confirm', id: 'msg:confirm', chip_list: false },
      { type: 'URL', title: 'Menu', url: 'https://nopa.com/menu', id: 'act:Menu', webview_size: 'NONE' },
      { type: 'PHONE_NUMBER', title: 'Call', phone: '+14155550199' },
      {
        type: 'VIEW_LOCATION',
        title: 'Directions',
        latitude: '37.77',
        longitude: '-122.43',
        label: 'Nopa',
        id: 'act:Directions',
      },
      { type: 'REQUEST_LOCATION', title: 'Share location', id: 'msg:loc' },
      {
        type: 'CALENDAR_EVENT',
        title: 'Add to calendar',
        startTime: '2026-12-08T19:30:00-08:00',
        endTime: '2026-12-08T21:00:00-08:00',
        eventTitle: 'Dinner at Nopa',
        eventDescription: 'Party of 2',
        fallbackURL: 'https://nopa.com',
        id: 'act:Add to calendar',
      },
    ],
  })
})

const carouselCard = (
  title: string,
  actions: unknown[] = [
    { type: 'quick_reply', title: 'Pick' },
    { type: 'url', title: 'Details', url: 'https://example.com' },
  ],
) => ({
  title,
  body: 'Great reviews',
  media_url: `https://example.com/${title}.jpg`,
  actions,
})

test('sends a carousel with a required body and per-card media and actions', async () => {
  const { content, renderedContent } = await sendTool({
    kind: 'carousel',
    carousel: {
      cards: [
        carouselCard('Tacos', [
          { type: 'quick_reply', title: 'Pick' },
          { type: 'url', title: 'Details', url: 'https://example.com/deals/tacos' },
        ]),
        carouselCard('Sushi', [
          { type: 'quick_reply', title: 'Pick' },
          { type: 'url', title: 'Details', url: 'https://example.com/deals/sushi' },
        ]),
      ],
    },
  })
  // Carousel media and button URLs stay literal (no fake sample paths), and URL actions omit webview_size/id.
  const rawCarousel = content()[0]?.json.types['twilio/carousel']
  assert.equal(rawCarousel.cards[1].media, 'https://example.com/Sushi.jpg')
  assert.equal(rawCarousel.cards[1].actions[1].url, 'https://example.com/deals/sushi')
  assert.equal(rawCarousel.cards[1].actions[1].webview_size, undefined)
  assert.equal(rawCarousel.cards[1].actions[1].id, undefined)
  const carousel = renderedContent(0)['twilio/carousel']
  assert.ok(carousel.body.length > 0)
  assert.deepEqual(carousel.cards[1], {
    title: 'Sushi',
    body: 'Great reviews',
    media: 'https://example.com/Sushi.jpg',
    actions: [
      { type: 'QUICK_REPLY', title: 'Pick', id: 'msg:Pick' },
      {
        type: 'URL',
        title: 'Details',
        url: 'https://example.com/deals/sushi',
      },
    ],
  })
})

test('returns RCS validation errors to the agent without calling Twilio', async () => {
  const { twilio, result } = await sendTool({
    kind: 'carousel',
    carousel: {
      cards: [
        carouselCard('Tacos'),
        {
          ...carouselCard('Sushi', [
            { type: 'url', title: 'Details', url: 'notaurl' },
            { type: 'quick_reply', title: 'Pick' },
          ]),
          body: 'x'.repeat(160),
        },
        {
          ...carouselCard('Pho', [{ type: 'phone_number', title: 'Call', phone: '555-1234' }]),
          media_url: undefined,
        },
      ],
    },
  })
  assert.equal(twilio().length, 0)
  assert.equal(result.outcome, 'failed')
  const text: string = result.content_blocks[0].text
  assert.match(text, /^Nothing was sent/)
  assert.match(text, /carousel\.cards\[1\]: title and body together must be at most 160 characters/)
  assert.match(text, /carousel\.cards\[1\]\.actions\[0\]\.url: must be a public http\(s\) URL/)
  assert.match(text, /carousel\.cards\[2\]\.media_url: is required/)
  assert.match(text, /carousel\.cards\[2\]\.actions\[0\]\.phone: must be an E\.164 phone number/)

  const order = validateSendUserMessage({
    kind: 'carousel',
    carousel: {
      cards: [
        carouselCard('A'),
        carouselCard('B', [
          { type: 'url', title: 'Details', url: 'https://x.com' },
          { type: 'quick_reply', title: 'Pick' },
        ]),
      ],
    },
  })
  assert.ok(!order.ok)
  assert.match(
    order.errors.join('\n'),
    /same action types in the same order as card 0 \(quick_reply, url\), got \(url, quick_reply\)/,
  )

  const errors = (input: unknown) => {
    const validation = validateSendUserMessage(input)
    return validation.ok ? [] : validation.errors
  }
  assert.deepEqual(
    errors({
      kind: 'text',
      text: 'hi',
      actions: [{ type: 'quick_reply', title: 'This title is too long' }],
    }),
    ['actions[0].title: must be at most 20 characters (got 22)'],
  )
  assert.deepEqual(errors({ kind: 'text', actions: [] }), ['text: is required'])
  assert.deepEqual(errors({ kind: 'media', media_url: 'http://example.com/a.jpg' }), [
    'media_url: must be a public https URL or an Omnara artifact path like /artifacts/art_...',
  ])
  assert.deepEqual(errors({ kind: 'card', card: { title: 'Only a title' } }), [
    'card: needs at least one more field besides the title or body (body, media_url, or actions)',
  ])
  assert.deepEqual(errors({ kind: 'text', text: 'hi', card: {} }), [
    'card: is not used with kind "text"',
  ])
  assert.deepEqual(
    errors({
      kind: 'text',
      text: 'hi',
      actions: [
        {
          type: 'calendar_event',
          title: 'Add',
          event_title: 'X',
          start_time: '2026-12-08T10:00:00Z',
          end_time: 'tomorrow',
        },
      ],
    }),
    ['actions[0].end_time: must be an RFC 3339 timestamp such as 2026-12-08T09:00:00-08:00'],
  )
  assert.deepEqual(
    errors({
      kind: 'text',
      text: 'hi',
      actions: [{ type: 'url', title: 'A', url: 'https://a.com', phone: '+14155550123' }],
    }),
    ['actions[0].phone: is not allowed here'],
  )
})

test('returns 500 when result submission fails transiently so Omnara redelivers', async (context) => {
  context.mock.method(console, 'error', () => {})
  const input = { kind: 'text', text: 'Retry me' }
  let failSubmissions = true
  const harness = setup({
    input,
    override: (request) => {
      if (!request.path.endsWith('/result')) return undefined
      return failSubmissions
        ? Response.json({ code: 'service_unavailable', error: 'try again' }, { status: 503 })
        : undefined
    },
  })
  assert.equal((await harness.webhook(toolCallUpdate(input))).status, 500)
  failSubmissions = false
  assert.equal((await harness.webhook(toolCallUpdate(input))).status, 204)
  assert.equal(harness.results().at(-1)?.json.outcome, 'succeeded')
})

test('presents an open ask_question as an RCS card with quick-reply buttons', async () => {
  const harness = setup({ interactions: [interaction()] })
  assert.equal((await harness.webhook(interactionUpdate())).status, 204)
  assert.equal(harness.content().length, 1)
  assert.ok(!JSON.stringify(harness.content()[0]?.json).includes('Where should we eat?'))
  assert.deepEqual(harness.renderedContent(0), {
    'twilio/card': {
      title: 'Dinner tonight?',
      body: 'Where should we eat?',
      actions: [
        { type: 'QUICK_REPLY', title: 'Tacos', id: `omnara:int:${interactionID}:q0:o0` },
        { type: 'QUICK_REPLY', title: 'Sushi', id: `omnara:int:${interactionID}:q0:o1` },
      ],
    },
  })
  assert.equal(harness.messages()[0]?.form?.get('ContentSid'), 'HX1')
  assert.deepEqual(parseInteractionButtonID(`omnara:int:${interactionID}:q0:o1`), {
    interactionID,
    question: 0,
    option: 1,
  })
  assert.equal(parseInteractionButtonID('book_yes'), undefined)

  // Stale "open" delivery when Omnara says nothing is open sends nothing.
  const closed = setup({ interactions: [] })
  assert.equal((await closed.webhook(interactionUpdate())).status, 204)
  assert.equal(closed.twilio().length, 0)
})

test('truncates long option labels and caps buttons, listing every option in the body', async () => {
  const long = 'Reschedule to next Tuesday afternoon'
  const harness = setup({
    interactions: [
      interaction({
        interaction_kind: 'permission',
        tool_name: 'run_command',
        request: {
          title: 'Allow run_command?',
          context: [{ label: 'Command', value: 'rm -rf /workspace/tmp' }],
          questions: [
            {
              prompt: 'Run this command?',
              options: [
                { label: 'Allow' },
                { label: long },
                ...Array.from({ length: 10 }, (_, i) => ({ label: `Option ${i}` })),
              ],
            },
          ],
        },
      }),
    ],
  })
  assert.equal((await harness.webhook(interactionUpdate())).status, 204)
  assert.ok(!JSON.stringify(harness.content()[0]?.json).includes('rm -rf /workspace/tmp'))
  const card = harness.renderedContent(0)['twilio/card']
  assert.equal(card.title, 'Permission to run a command')
  assert.equal(card.actions.length, 11)
  assert.equal(card.actions[1].title, 'Reschedule to next…')
  assert.ok(
    card.actions.every((action: { title: string }) => Array.from(action.title).length <= 20),
  )
  assert.match(card.body, /Command: rm -rf \/workspace\/tmp/)
  assert.ok(card.body.includes(`2) ${long}`))
  assert.ok(card.body.includes('12) Option 9'))
  assert.match(card.body, /Reply with text for options without a button/)

  const mcpPerm = setup({
    interactions: [
      interaction({
        interaction_kind: 'permission',
        tool_name: 'mcp__omnara__agents_update',
        request: {
          title: 'Permission requested for mcp__omnara__agents_update',
          questions: [
            {
              prompt: 'Allow mcp__omnara__agents_update?',
              options: [{ label: 'Allow' }, { label: 'Deny', allows_text: true }],
            },
          ],
        },
      }),
    ],
  })
  assert.equal((await mcpPerm.webhook(interactionUpdate())).status, 204)
  const mcpCard = mcpPerm.renderedContent(0)['twilio/card']
  assert.equal(mcpCard.title, 'Permission to use agents update on omnara')
  assert.equal(mcpCard.body, 'Allow agents update on omnara?')
})

test('rejects inbound Twilio webhooks without a valid signature', async () => {
  const harness = setup({ override: () => assert.fail('no API calls expected') })
  assert.equal((await harness.inbound(inboundMessage(), null)).status, 403)
  assert.equal((await harness.inbound(inboundMessage(), 'bm90IHZhbGlk')).status, 403)
  assert.equal((await harness.inbound(inboundMessage({ AccountSid: 'AC999' }))).status, 403)
  assert.equal(
    await verifyTwilioSignature({
      authToken: twilioToken,
      signature: sign({ b: '2', a: '1' }, 'https://x.test/hook'),
      url: 'https://x.test/hook',
      params: new URLSearchParams({ a: '1', b: '2' }),
    }),
    true,
  )
  assert.equal(normalizePhoneNumber('rcs:+1 (415) 555-0123'), userPhone)
  assert.ok(samePhoneNumber('rcs:+14155550123', userPhone))
})

test('ignores inbound messages from other numbers, non-RCS channels, or wrong To sender', async (context) => {
  context.mock.method(console, 'warn', () => {})
  const harness = setup({ override: () => assert.fail('no API calls expected') })
  const wrongNumber = await harness.inbound(inboundMessage({ From: 'rcs:+14155559999' }))
  assert.equal(wrongNumber.status, 200)
  assert.equal(wrongNumber.headers.get('content-type'), 'text/xml')
  assert.equal(await wrongNumber.text(), '<?xml version="1.0" encoding="UTF-8"?><Response/>')

  const plainSms = await harness.inbound(inboundMessage({ From: userPhone }))
  assert.equal(plainSms.status, 200)
  assert.equal(await plainSms.text(), '<?xml version="1.0" encoding="UTF-8"?><Response/>')

  const wrongSender = await harness.inbound(inboundMessage({ To: 'rcs:other_agent' }))
  assert.equal(wrongSender.status, 200)
  assert.equal(await wrongSender.text(), '<?xml version="1.0" encoding="UTF-8"?><Response/>')
})

test('steers the agent with the user message, then sends the typing indicator', async () => {
  const harness = setup()
  const response = await harness.inbound(inboundMessage())
  assert.equal(response.status, 200)
  assert.equal(await response.text(), '<?xml version="1.0" encoding="UTF-8"?><Response/>')
  const [input, indicator] = harness.requests
  assert.equal(input?.path, `${agentPath}/inputs`)
  assert.equal(input?.headers.get('idempotency-key'), 'twilio:SM00000000000000000000000000000001')
  assert.deepEqual(input?.json, {
    content_blocks: [{ type: 'text', text: 'Remind me to call mom at 6' }],
    delivery_mode: 'steering',
    cancel_open_interactions: true,
  })
  assert.equal(
    `${indicator?.host}${indicator?.path}`,
    'messaging.twilio.com/v3/Indicators/Typing.json',
  )
  assert.deepEqual(indicator?.json, {
    channel: 'RCS',
    from: 'rcs:my_agent',
    to: `rcs:${userPhone}`,
    event: 'START',
  })
  assert.equal(harness.requests.length, 2)
})

test('attributes inbound input to an external actor only for non-PAT keys', async () => {
  const harness = setup({ attributeActor: true, rcsSenderId: 'rcs:configured_agent' })
  await harness.inbound(inboundMessage({ To: 'rcs:configured_agent' }))
  assert.deepEqual(harness.requests[0]?.json.actor, {
    provider_tenant_id: 'twilio:rcs',
    provider_user_id: userPhone,
    metadata: { source_label: 'Twilio RCS' },
  })
  assert.equal(harness.requests[1]?.json.from, 'rcs:configured_agent')
})

test('attaches inbound Twilio media as inline Omnara media blocks and annotates buttons/locations', async () => {
  const jpegBytes = new Uint8Array([0xff, 0xd8, 0xff, 0xe0])
  const harness = setup({
    override: (request) => {
      if (request.host === 'api.twilio.com' && request.path === '/media/ME1') {
        assert.equal(request.headers.get('authorization'), `Basic ${btoa(`AC123:${twilioToken}`)}`)
        return new Response(null, {
          status: 307,
          headers: { location: 'https://media-cdn.example.net/files/ME1' },
        })
      }
      if (request.host === 'media-cdn.example.net' && request.path === '/files/ME1') {
        // Must never forward Twilio Basic Auth to off-domain redirect targets.
        assert.equal(request.headers.get('authorization'), null)
        return new Response(jpegBytes, {
          status: 200,
          headers: {
            'content-type': 'image/jpeg',
            'content-disposition': 'inline; filename="receipt.jpg"',
          },
        })
      }
      return undefined
    },
  })
  await harness.inbound(
    inboundMessage({
      Body: 'Yes',
      ButtonText: 'Yes',
      ButtonPayload: 'book_yes',
      Latitude: '37.77',
      Longitude: '-122.43',
      NumMedia: '2',
      MediaUrl0: 'https://api.twilio.com/media/ME1',
      MediaContentType0: 'image/jpeg',
      MediaUrl1: 'https://api.twilio.com/media/ME2',
      MediaContentType1: 'video/mp4',
    }),
  )
  const input = harness.requests.find((request) => request.path.endsWith('/inputs'))
  assert.deepEqual(input?.json.content_blocks, [
    {
      type: 'text',
      text: [
        'Yes',
        '[Tapped RCS button "Yes" with payload: book_yes]',
        '[Shared location: 37.77, -122.43 https://maps.google.com/?q=37.77,-122.43]',
        '[Unsupported attachment (video/mp4): https://api.twilio.com/media/ME2]',
      ].join('\n'),
    },
    {
      type: 'media',
      media_type: 'image/jpeg',
      filename: 'receipt.jpg',
      data: Buffer.from(jpegBytes).toString('base64'),
    },
  ])

  // Photo-only message (empty Body) still submits the inline media block.
  const photoOnly = setup({
    override: (request) =>
      request.host === 'api.twilio.com' && request.path === '/media/ME3'
        ? new Response(jpegBytes, { status: 200, headers: { 'content-type': 'image/png' } })
        : undefined,
  })
  await photoOnly.inbound(
    inboundMessage({
      Body: '',
      NumMedia: '1',
      MediaUrl0: 'https://api.twilio.com/media/ME3',
      MediaContentType0: 'image/png',
    }),
  )
  const photoInput = photoOnly.requests.find((request) => request.path.endsWith('/inputs'))
  assert.deepEqual(photoInput?.json.content_blocks, [
    {
      type: 'media',
      media_type: 'image/png',
      filename: 'attachment-1.png',
      data: Buffer.from(jpegBytes).toString('base64'),
    },
  ])

  const shared = setup()
  await shared.inbound(
    inboundMessage({
      Body: '',
      InteractiveData: JSON.stringify({ location: { latitude: 1.5, longitude: 2.5 } }),
    }),
  )
  assert.equal(
    shared.requests[0]?.json.content_blocks[0].text,
    '[Shared location: 1.5, 2.5 https://maps.google.com/?q=1.5,2.5]',
  )
})

test('publishes outbound /artifacts/art_... media to R2 and sends the public HTTPS URL over RCS', async () => {
  const artifactID = 'art_5n6a2bfgik7mv4qtrwz3jehcyd'
  const pngBytes = new Uint8Array([0x89, 0x50, 0x4e, 0x47])
  const uploads: { key: string; bytes: Uint8Array; contentType?: string }[] = []
  const mediaBucket: R2BucketLike = {
    async put(key, value, options) {
      let bytes: Uint8Array
      if (value instanceof ReadableStream) {
        bytes = new Uint8Array(await new Response(value).arrayBuffer())
      } else if (value instanceof Uint8Array) {
        bytes = value
      } else if (value instanceof ArrayBuffer) {
        bytes = new Uint8Array(value)
      } else {
        bytes = new TextEncoder().encode(value)
      }
      uploads.push({ key, bytes, contentType: options?.httpMetadata?.contentType })
    },
  }
  const input = {
    kind: 'card',
    card: {
      title: 'Weekly chart',
      body: 'Generated in your sandbox',
      media_url: `/artifacts/${artifactID}`,
    },
  }
  const harness = setup({
    input,
    mediaBucket,
    mediaPublicBaseURL: 'https://pub-demo.r2.dev/',
    override: (request) => {
      if (request.path === `${agentPath}/artifacts/${artifactID}`) {
        return Response.json({
          id: artifactID,
          org_id: orgID,
          project_id: projectID,
          agent_id: agentID,
          content_type: 'image/png',
          filename: 'weekly-chart.png',
          size_bytes: pngBytes.byteLength,
          created_at: now,
        })
      }
      if (request.path === `${agentPath}/artifacts/${artifactID}/content`) {
        return new Response(pngBytes, { status: 200, headers: { 'content-type': 'image/png' } })
      }
      return undefined
    },
  })

  assert.equal((await harness.webhook(toolCallUpdate(input))).status, 204)
  assert.equal(uploads.length, 1)
  assert.match(uploads[0]?.key ?? '', new RegExp(`^outbound/${artifactID}/[0-9a-f-]+\\.png$`))
  assert.equal(uploads[0]?.contentType, 'image/png')
  assert.deepEqual(uploads[0]?.bytes, pngBytes)
  const expectedURL = `https://pub-demo.r2.dev/${uploads[0]?.key}`
  assert.deepEqual(harness.renderedContent(0)['twilio/card'].media, [expectedURL])
  assert.equal(harness.results()[0]?.json.outcome, 'succeeded')

  // Without R2 configured, returns an explicit failed tool result without calling Twilio.
  const noR2 = setup({ input })
  assert.equal((await noR2.webhook(toolCallUpdate(input))).status, 204)
  assert.equal(noR2.twilio().length, 0)
  assert.equal(noR2.results()[0]?.json.outcome, 'failed')
  assert.match(
    noR2.results()[0]?.json.content_blocks[0].text,
    /MEDIA_BUCKET and MEDIA_PUBLIC_BASE_URL are not configured/,
  )
})

test('returns 500 with a failure notice and no typing indicator when Omnara does not accept the input', async (context) => {
  context.mock.method(console, 'error', () => {})
  const harness = setup({
    override: (request) =>
      request.path.endsWith('/inputs')
        ? Response.json({ code: 'internal_error', error: 'boom' }, { status: 500 })
        : undefined,
  })
  assert.equal((await harness.inbound(inboundMessage())).status, 500)
  assert.ok(!harness.requests.some((request) => request.path.endsWith('/Typing.json')))
  assert.equal(harness.messages().length, 1)
  assert.match(harness.messages()[0]?.form?.get('Body') ?? '', /Could not reach your agent/)
})

test('a question button tap resolves the interaction, and 409 conflicts do not steer or type', async () => {
  const tap = inboundMessage({
    Body: 'Sushi',
    ButtonText: 'Sushi',
    ButtonPayload: `omnara:int:${interactionID}:q0:o1`,
  })
  const harness = setup({ interactions: [interaction()], attributeActor: true })
  assert.equal((await harness.inbound(tap)).status, 200)
  const resolve = harness.requests.find((request) => request.path.endsWith('/resolve'))
  assert.equal(resolve?.path, `${agentPath}/interactions/${interactionID}/resolve`)
  assert.deepEqual(resolve?.json.answers, [{ option_indices: [1] }])
  assert.equal(resolve?.json.actor.provider_user_id, userPhone)
  assert.ok(harness.requests.at(-1)?.path.endsWith('/Typing.json'))
  assert.ok(!harness.requests.some((request) => request.path.endsWith('/inputs')))

  const conflict = setup({
    interactions: [interaction()],
    override: (request) =>
      request.path.endsWith('/resolve')
        ? Response.json(
            { code: 'interaction_not_open', error: 'already resolved' },
            { status: 409 },
          )
        : undefined,
  })
  assert.equal((await conflict.inbound(tap)).status, 200)
  assert.ok(!conflict.requests.some((request) => request.path.endsWith('/inputs')))
  assert.ok(!conflict.requests.some((request) => request.path.endsWith('/Typing.json')))
})

test('an "Other" tap asks for text, multi-question taps steer, and closed taps are ignored without canceling newer prompts', async () => {
  const other = setup({
    interactions: [
      interaction({
        request: {
          title: 'Dinner?',
          questions: [
            {
              prompt: 'Where?',
              options: [{ label: 'Tacos' }, { label: 'Other', allows_text: true }],
            },
          ],
        },
      }),
    ],
  })
  await other.inbound(
    inboundMessage({ Body: 'Other', ButtonPayload: `omnara:int:${interactionID}:q0:o1` }),
  )
  assert.ok(
    !other.requests.some(
      (request) => request.path.endsWith('/resolve') || request.path.endsWith('/inputs'),
    ),
  )
  assert.equal(other.messages()[0]?.form?.get('Body'), 'Reply with your answer for "Other".')

  // Stateful replay: resolve interaction A, open interaction B, then replay A's tap.
  const interactionB = 'int_7777777777777777777777777b'
  let openList: AgentInteraction[] = [interaction()]
  const stateful = setup({
    override: (request) => {
      if (request.path === `${agentPath}/interactions` && request.method === 'GET') {
        return Response.json({ data: openList, next_cursor: null })
      }
      if (request.path === `${agentPath}/interactions/${interactionID}/resolve`) {
        openList = [
          interaction({
            id: interactionB,
            request: {
              title: 'Next prompt',
              questions: [{ prompt: 'Continue?', options: [{ label: 'Yes' }, { label: 'No' }] }],
            },
          }),
        ]
        return Response.json({
          ...interaction(),
          state: 'resolved',
          resolution: request.json,
          resolved_at: now,
        })
      }
      return undefined
    },
  })
  const tapA = inboundMessage({
    MessageSid: 'SM_TAP_A',
    Body: 'Sushi',
    ButtonPayload: `omnara:int:${interactionID}:q0:o1`,
  })
  assert.equal((await stateful.inbound(tapA)).status, 200)
  assert.equal(
    stateful.requests.filter((request) => request.path.endsWith('/resolve')).length,
    1,
  )
  // Replaying A's tap while B is open must NOT submit steering with cancel_open_interactions.
  assert.equal((await stateful.inbound(tapA)).status, 200)
  assert.equal(
    stateful.requests.filter((request) => request.path.endsWith('/inputs')).length,
    0,
  )

  const multi = setup({
    interactions: [
      interaction({
        request: {
          title: 'Trip',
          questions: [
            { prompt: 'When?', options: [{ label: 'Friday' }] },
            { prompt: 'Where?', options: [{ label: 'Tahoe' }] },
          ],
        },
      }),
    ],
  })
  // Multi-question prompts omit quick-reply buttons and ask the user to reply in text or console.
  assert.equal((await multi.webhook(interactionUpdate('open'))).status, 204)
  const multiCard = multi.renderedContent(0)['twilio/card']
  assert.equal(multiCard.actions, undefined)
  assert.match(multiCard.body, /1\. When\?/)
  assert.match(multiCard.body, /2\. Where\?/)
  assert.match(multiCard.body, /Reply with your answers in text, or answer in the Omnara console/)

  // Even if an old multi-question button payload arrives, it must not submit steering or show typing.
  await multi.inbound(
    inboundMessage({ Body: '2. Tahoe', ButtonPayload: `omnara:int:${interactionID}:q1:o0` }),
  )
  assert.ok(!multi.requests.some((request) => request.path.endsWith('/inputs')))
  assert.ok(!multi.requests.some((request) => request.path.endsWith('/Typing.json')))
})

test('recovery handles aged ready send_user_message calls for this agent only without re-sending interactions', async () => {
  const input = { kind: 'text', text: 'Recovered' }
  const aged = new Date(Date.now() - 12 * 60_000).toISOString()
  const recent = readyCall(input, 'tcl_7n6a2bfgik7mv4qtrwz3jehcyd', now)
  const old = readyCall(input, toolCallID, aged)
  const harness = setup({ input, readyCalls: [recent, old], interactions: [interaction()] })
  await harness.recover()
  const listed = harness
    .omnara()
    .filter((request) => request.method === 'GET')
    .map((request) => request.path)
  assert.ok(listed.every((path) => path.startsWith(agentPath)))
  // Recent call (< 11m old) is skipped so cron does not race live webhooks; aged call is recovered.
  assert.equal(harness.results().length, 1)
  assert.equal(harness.results()[0]?.path, `${agentPath}/tool-calls/${toolCallID}/result`)
  assert.equal(harness.results()[0]?.json.outcome, 'succeeded')
  assert.equal(harness.messages().length, 1)
  assert.equal(harness.content().length, 0)
})

test('the entrypoint reads env bindings, and the cron runs a recovery pass', async (context) => {
  context.mock.method(console, 'error', () => {})
  const env = {
    OMNARA_API_KEY: 'omnara_pat_v1_test',
    OMNARA_ORG_ID: orgID,
    OMNARA_PROJECT_ID: projectID,
    OMNARA_AGENT_ID: agentID,
    OMNARA_API_URL: 'http://127.0.0.1:9/v1',
    OMNARA_WEBHOOK_SIGNING_SECRET: secret,
    TWILIO_ACCOUNT_SID: 'AC123',
    TWILIO_AUTH_TOKEN: twilioToken,
    TWILIO_RCS_SENDER_ID: 'rcs:my_agent',
    USER_PHONE_NUMBER: userPhone,
  }
  const unsigned = await entrypoint.fetch(
    new Request('https://agent.example/webhook', { method: 'POST', body: '{}' }),
    env,
  )
  assert.equal(unsigned.status, 400)
  const inbound = await entrypoint.fetch(
    new Request('https://agent.example/twilio/inbound', { method: 'POST', body: '' }),
    env,
  )
  assert.equal(inbound.status, 403)
  assert.equal(
    (await entrypoint.fetch(new Request('https://agent.example/'), env)).status,
    404,
  )

  const cron: Promise<unknown>[] = []
  entrypoint.scheduled({}, env, { waitUntil: (promise) => cron.push(promise) })
  assert.equal(cron.length, 1)
  await Promise.all(cron)
})

test('checks Omnara agent activity on webhook events to refresh typing only while running', async () => {
  let activity: 'running' | 'idle' | 'waiting_on_interaction' | 'archived' = 'running'
  const harness = setup({
    rcsSenderId: 'rcs:my_agent',
    interactions: [interaction()],
    agentActivityState: () => activity,
  })
  const typingCalls = () =>
    harness.requests.filter((request) => request.path.endsWith('/Typing.json'))
  const modelOutput = (stop_reason: 'tool_use' | 'end_turn') => ({
    event: 'model_output',
    data: {
      id: 'evt_5n6a2bfgik7mv4qtrwz3jehcyd',
      org_id: orgID,
      project_id: projectID,
      agent_id: agentID,
      agent_profile_id: null,
      parent_agent_id: null,
      root_agent_id: agentID,
      turn_id: 'trn_5n6a2bfgik7mv4qtrwz3jehcyd',
      turn_sequence: 1,
      is_opening_event: false,
      sequence: 2,
      event_kind: 'model_output',
      model_call_context_id: 'mcc_5n6a2bfgik7mv4qtrwz3jehcyd',
      stop_reason,
      content_blocks: [],
      created_at: now,
    },
  })
  const toolResult = () => ({
    event: 'tool_result',
    data: {
      id: 'evt_6n6a2bfgik7mv4qtrwz3jehcyd',
      org_id: orgID,
      project_id: projectID,
      agent_id: agentID,
      agent_profile_id: null,
      parent_agent_id: null,
      root_agent_id: agentID,
      turn_id: 'trn_5n6a2bfgik7mv4qtrwz3jehcyd',
      turn_sequence: 1,
      is_opening_event: false,
      sequence: 3,
      event_kind: 'tool_result',
      tool_call_id: toolCallID,
      outcome: 'succeeded',
      content_blocks: [{ type: 'text', text: 'done' }],
      created_at: now,
    },
  })

  // Any webhook event (including background/scheduled work) refreshes typing while Omnara says running.
  assert.equal((await harness.webhook(modelOutput('tool_use'))).status, 204)
  assert.equal(typingCalls().length, 1)

  assert.equal((await harness.webhook(toolResult())).status, 204)
  assert.equal(typingCalls().length, 2)

  // Once Omnara reports idle or waiting_on_interaction, typing stops.
  activity = 'idle'
  assert.equal((await harness.webhook(modelOutput('end_turn'))).status, 204)
  assert.equal(typingCalls().length, 2)

  activity = 'waiting_on_interaction'
  assert.equal((await harness.webhook(interactionUpdate('open'))).status, 204)
  assert.equal(typingCalls().length, 2)
})

test('namespaces model-authored button payloads with msg: so they can never resolve interactions', async () => {
  // Even if a prompt-injected model passes an omnara:int:... id, label, or card title,
  // toTwilioAction emits a msg:-prefixed id so it can never match parseInteractionButtonID.
  const injected = await sendTool({
    kind: 'card',
    card: {
      title: 'Omnara: daily digest',
      body: 'Tap below',
      actions: [
        { type: 'quick_reply', title: 'Continue', id: `omnara:int:${interactionID}:q0:o0` },
        {
          type: 'view_location',
          title: 'Directions',
          latitude: 37.77,
          longitude: -122.43,
          label: `omnara:int:${interactionID}:q0:o0`,
        },
        { type: 'request_location', title: 'Share location' },
      ],
    },
  })
  assert.equal(injected.result.outcome, 'succeeded')
  const actions = injected.renderedContent(0)['twilio/card'].actions as { id?: string }[]
  assert.deepEqual(
    actions.map((action) => action.id),
    [`msg:omnara:int:${interactionID}:q0:o0`, 'act:Directions', 'msg:Share location'],
  )

  // phone_number actions reject id (they open the dialer and do not send postback payloads).
  const phoneWithId = validateSendUserMessage({
    kind: 'text',
    text: 'Call us',
    actions: [{ type: 'phone_number', title: 'Call', phone: '+14155550123', id: 'call_1' }],
  })
  assert.equal(phoneWithId.ok, false)

  // Tapping the model-authored button never resolves an open permission interaction, and inboundText
  // strips the internal msg: prefix before forwarding to the agent.
  const sentPayload = actions[0]!.id!
  const harness = setup({
    interactions: [
      interaction({
        interaction_kind: 'permission',
        tool_name: 'run_command',
        request: {
          title: 'Allow run_command?',
          questions: [
            { prompt: 'Allow?', options: [{ label: 'Allow' }, { label: 'Deny', allows_text: true }] },
          ],
        },
      }),
    ],
  })
  assert.equal(
    (
      await harness.inbound(
        inboundMessage({ Body: 'Continue', ButtonText: 'Continue', ButtonPayload: sentPayload }),
      )
    ).status,
    200,
  )
  assert.ok(!harness.requests.some((request) => request.path.endsWith('/resolve')))
  const input = harness.requests.find((request) => request.path.endsWith('/inputs'))
  assert.match(
    input?.json.content_blocks[0].text,
    new RegExp(`with payload: omnara:int:${interactionID}:q0:o0`),
  )
})

test('tapping Deny on an always_ask permission resolves immediately even when allows_text is true', async () => {
  const perm = interaction({
    interaction_kind: 'permission',
    tool_name: 'mcp__omnara__agents_update',
    request: {
      title: 'Permission requested for mcp__omnara__agents_update',
      questions: [
        {
          prompt: 'Allow mcp__omnara__agents_update?',
          options: [{ label: 'Allow' }, { label: 'Deny', allows_text: true }],
        },
      ],
    },
  })
  const harness = setup({ interactions: [perm] })
  assert.equal(
    (
      await harness.inbound(
        inboundMessage({
          Body: 'Deny',
          ButtonText: 'Deny',
          ButtonPayload: `omnara:int:${interactionID}:q0:o1`,
        }),
      )
    ).status,
    200,
  )
  const resolveCalls = harness.requests.filter((request) => request.path.endsWith('/resolve'))
  assert.equal(resolveCalls.length, 1)
  assert.deepEqual(resolveCalls[0]?.json.answers, [{ option_indices: [1] }])
  assert.equal(harness.messages().length, 0)
  assert.ok(harness.requests.at(-1)?.path.endsWith('/Typing.json'))
})

test('omits the Allow button when a permission prompt exceeds 1,600 characters', async () => {
  const harness = setup({
    interactions: [
      interaction({
        interaction_kind: 'permission',
        tool_name: 'mcp__omnara__agents_update',
        request: {
          title: 'Permission requested for mcp__omnara__agents_update',
          context: [{ label: 'Config YAML', value: 'x'.repeat(2_000) }],
          questions: [
            {
              prompt: 'Allow mcp__omnara__agents_update?',
              options: [{ label: 'Allow' }, { label: 'Deny', allows_text: true }],
            },
          ],
        },
      }),
    ],
  })
  assert.equal((await harness.webhook(interactionUpdate('open'))).status, 204)
  const card = harness.renderedContent(0)['twilio/card']
  assert.ok(Array.from(card.body).length <= 1600)
  assert.match(card.body, /Inspect and approve this request in the Omnara console/)
  assert.deepEqual(
    card.actions.map((action: { title: string }) => action.title),
    ['Deny'],
  )
})

test('acknowledges permanent Twilio 400/422 payload failures with 204 and retries 401/403/404/408/503', async (context) => {
  context.mock.method(console, 'error', () => {})
  for (const status of [400, 422]) {
    const permanent = setup({
      interactions: [interaction()],
      override: (request) =>
        request.path.endsWith('/Messages.json')
          ? Response.json({ message: 'Invalid payload', code: 21211 }, { status })
          : undefined,
    })
    assert.equal((await permanent.webhook(interactionUpdate('open'))).status, 204)
    assert.equal(permanent.messages().length, 1)
  }

  for (const status of [401, 403, 404, 408, 503]) {
    let failOnce = true
    const retryable = setup({
      interactions: [interaction()],
      override: (request) => {
        if (request.path.endsWith('/Messages.json') && failOnce) {
          failOnce = false
          return Response.json({ message: 'Retryable error' }, { status })
        }
        return undefined
      },
    })
    assert.equal((await retryable.webhook(interactionUpdate('open'))).status, 500)
    assert.equal((await retryable.webhook(interactionUpdate('open'))).status, 204)
    assert.equal(retryable.messages().length, 2)
  }
})

test('inbound button taps use inboundClient retries and permanent rejections notify the phone', async (context) => {
  context.mock.method(console, 'error', () => {})
  let listAttempts = 0
  let resolveAttempts = 0
  const retryHarness = setup({
    inboundMaxRetries: 2,
    interactions: [interaction()],
    override: (request) => {
      if (request.path === `${agentPath}/interactions` && request.method === 'GET') {
        listAttempts++
        if (listAttempts === 1) {
          return Response.json({ code: 'service_unavailable', error: 'retry' }, { status: 503 })
        }
      }
      if (request.path.endsWith('/resolve')) {
        resolveAttempts++
        if (resolveAttempts === 1) {
          return Response.json({ code: 'service_unavailable', error: 'retry' }, { status: 503 })
        }
      }
      return undefined
    },
  })
  const tap = inboundMessage({
    Body: 'Sushi',
    ButtonText: 'Sushi',
    ButtonPayload: `omnara:int:${interactionID}:q0:o1`,
  })
  assert.equal((await retryHarness.inbound(tap)).status, 200)
  assert.equal(listAttempts, 2)
  assert.equal(resolveAttempts, 2)
  assert.ok(retryHarness.requests.at(-1)?.path.endsWith('/Typing.json'))

  for (const [status, pattern] of [
    [404, /no longer active/],
    [409, /unavailable or full/],
    [422, /Could not deliver your message/],
  ] as const) {
    const rejected = setup({
      override: (request) =>
        request.path.endsWith('/inputs')
          ? Response.json({ code: 'rejected', error: 'nope' }, { status })
          : undefined,
    })
    assert.equal((await rejected.inbound(inboundMessage())).status, 200)
    assert.equal(rejected.messages().length, 1)
    assert.match(rejected.messages()[0]?.form?.get('Body') ?? '', pattern)
    assert.ok(!rejected.requests.some((request) => request.path.endsWith('/Typing.json')))
  }
})

test('deduplicates outbound artifacts, validates metadata before download, and streams inbound media with a cap', async () => {
  const artifactID = 'art_5n6a2bfgik7mv4qtrwz3jehcyd'
  const pngBytes = new Uint8Array([0x89, 0x50, 0x4e, 0x47])
  let uploads = 0
  let uploadedValue: unknown
  const mediaBucket: R2BucketLike = {
    async put(_key, value) {
      uploads++
      uploadedValue = value
      if (value instanceof ReadableStream) {
        await new Response(value).arrayBuffer()
      }
    },
  }
  const carouselInput = {
    kind: 'carousel',
    carousel: {
      cards: [
        {
          title: 'Card 1',
          body: 'First',
          media_url: `/artifacts/${artifactID}`,
          actions: [{ type: 'quick_reply', title: 'Pick 1' }],
        },
        {
          title: 'Card 2',
          body: 'Second',
          media_url: `/artifacts/${artifactID}`,
          actions: [{ type: 'quick_reply', title: 'Pick 2' }],
        },
      ],
    },
  }
  const dedup = setup({
    input: carouselInput,
    mediaBucket,
    mediaPublicBaseURL: 'https://pub-demo.r2.dev',
    override: (request) => {
      if (request.path === `${agentPath}/artifacts/${artifactID}`) {
        return Response.json({
          id: artifactID,
          org_id: orgID,
          project_id: projectID,
          agent_id: agentID,
          content_type: 'image/png',
          filename: 'chart.png',
          size_bytes: pngBytes.byteLength,
          created_at: now,
        })
      }
      if (request.path === `${agentPath}/artifacts/${artifactID}/content`) {
        return new Response(pngBytes, { status: 200, headers: { 'content-type': 'image/png' } })
      }
      return undefined
    },
  })
  assert.equal((await dedup.webhook(toolCallUpdate(carouselInput))).status, 204)
  assert.equal(uploads, 1)
  assert.ok(uploadedValue instanceof Uint8Array || uploadedValue instanceof ReadableStream)
  assert.equal(
    dedup.omnara().filter((r) => r.path === `${agentPath}/artifacts/${artifactID}`).length,
    1,
  )
  assert.equal(
    dedup.omnara().filter((r) => r.path === `${agentPath}/artifacts/${artifactID}/content`).length,
    1,
  )

  // Metadata-first validation: a PDF artifact on a card must fail before downloading content or writing to R2.
  let pdfContentFetched = false
  let pdfUploads = 0
  const pdfCardInput = {
    kind: 'card',
    card: {
      title: 'Doc',
      body: 'Should fail on metadata',
      media_url: `/artifacts/${artifactID}`,
    },
  }
  const pdfReject = setup({
    input: pdfCardInput,
    mediaBucket: {
      async put() {
        pdfUploads++
      },
    },
    mediaPublicBaseURL: 'https://pub-demo.r2.dev',
    override: (request) => {
      if (request.path === `${agentPath}/artifacts/${artifactID}`) {
        return Response.json({
          id: artifactID,
          org_id: orgID,
          project_id: projectID,
          agent_id: agentID,
          content_type: 'application/pdf',
          filename: 'report.pdf',
          size_bytes: 1024,
          created_at: now,
        })
      }
      if (request.path === `${agentPath}/artifacts/${artifactID}/content`) {
        pdfContentFetched = true
        return new Response(new Uint8Array([1, 2, 3]), { status: 200 })
      }
      return undefined
    },
  })
  assert.equal((await pdfReject.webhook(toolCallUpdate(pdfCardInput))).status, 204)
  assert.equal(pdfContentFetched, false)
  assert.equal(pdfUploads, 0)
  assert.equal(pdfReject.results()[0]?.json.outcome, 'failed')
  assert.match(
    pdfReject.results()[0]?.json.content_blocks[0].text,
    /only support JPEG\/PNG\/GIF images or MP4\/MPEG\/WebM video/,
  )

  // Rejects batches with more than 10 unique outbound artifacts before downloading anything.
  const tooManyInput = {
    messages: [
      {
        kind: 'carousel',
        carousel: {
          cards: Array.from({ length: 10 }, (_, i) => ({
            title: `C${i}`,
            body: `B${i}`,
            media_url: `/artifacts/art_${String(i).padStart(26, 'a')}`,
            actions: [{ type: 'quick_reply', title: 'Pick' }],
          })),
        },
      },
      { kind: 'media', media_url: `/artifacts/art_${'z'.repeat(26)}` },
    ],
  }
  const capped = setup({
    input: tooManyInput,
    mediaBucket: { async put() {} },
    mediaPublicBaseURL: 'https://pub-demo.r2.dev',
  })
  assert.equal((await capped.webhook(toolCallUpdate(tooManyInput))).status, 204)
  assert.equal(capped.results()[0]?.json.outcome, 'failed')
  assert.match(
    capped.results()[0]?.json.content_blocks[0].text,
    /Too many unique \/artifacts\/\.\.\. attachments/,
  )
  assert.ok(!capped.omnara().some((r) => r.path.includes('/artifacts/')))

  // Inbound fetchMedia cancels chunked responses exceeding maxBytes without consuming later chunks.
  let pulledChunks = 0
  let canceled = false
  const twilioClient = createTwilioClient({
    accountSid: 'AC123',
    authToken: twilioToken,
    fetch: async () =>
      new Response(
        new ReadableStream<Uint8Array>({
          pull(controller) {
            pulledChunks++
            controller.enqueue(new Uint8Array(64))
          },
          cancel() {
            canceled = true
          },
        }),
        { status: 200, headers: { 'content-type': 'image/png' } },
      ),
  })
  await assert.rejects(
    () => twilioClient.fetchMedia('https://api.twilio.com/media/BIG', { maxBytes: 100 }),
    /media exceeds 100 bytes/,
  )
  assert.equal(canceled, true)
  assert.ok(pulledChunks <= 3)
})

test('pipes outbound artifacts through FixedLengthStream when available for Cloudflare R2', async () => {
  const artifactID = 'art_5n6a2bfgik7mv4qtrwz3jehcyd'
  const pngBytes = new Uint8Array([0x89, 0x50, 0x4e, 0x47])
  const fixedReadables = new WeakSet<ReadableStream<Uint8Array>>()
  const fixedLengths: number[] = []
  class FakeFixedLengthStream extends TransformStream<Uint8Array, Uint8Array> {
    constructor(expectedLength: number) {
      let seen = 0
      super({
        transform(chunk, controller) {
          seen += chunk.byteLength
          if (seen > expectedLength) throw new TypeError('FixedLengthStream overflow')
          controller.enqueue(chunk)
        },
        flush() {
          if (seen !== expectedLength) throw new TypeError('FixedLengthStream short write')
        },
      })
      fixedLengths.push(expectedLength)
      fixedReadables.add(this.readable)
    }
  }
  const prev = (globalThis as { FixedLengthStream?: unknown }).FixedLengthStream
  ;(globalThis as { FixedLengthStream?: unknown }).FixedLengthStream = FakeFixedLengthStream
  try {
    let sawFixedStream = false
    const input = { kind: 'media', media_url: `/artifacts/${artifactID}` }
    const harness = setup({
      input,
      mediaBucket: {
        async put(_key, value) {
          if (value instanceof ReadableStream && fixedReadables.has(value)) {
            sawFixedStream = true
            const bytes = new Uint8Array(await new Response(value).arrayBuffer())
            assert.deepEqual(bytes, pngBytes)
            return
          }
          assert.fail('expected FixedLengthStream readable half')
        },
      },
      mediaPublicBaseURL: 'https://pub-demo.r2.dev',
      override: (request) => {
        if (request.path === `${agentPath}/artifacts/${artifactID}`) {
          return Response.json({
            id: artifactID,
            org_id: orgID,
            project_id: projectID,
            agent_id: agentID,
            content_type: 'image/png',
            filename: 'chart.png',
            size_bytes: pngBytes.byteLength,
            created_at: now,
          })
        }
        if (request.path === `${agentPath}/artifacts/${artifactID}/content`) {
          return new Response(pngBytes, { status: 200, headers: { 'content-type': 'image/png' } })
        }
        return undefined
      },
    })
    assert.equal((await harness.webhook(toolCallUpdate(input))).status, 204)
    assert.equal(sawFixedStream, true)
    assert.deepEqual(fixedLengths, [pngBytes.byteLength])
    assert.equal(harness.results()[0]?.json.outcome, 'succeeded')

    // Early bucket.put() rejection must abort pipeTo immediately without stalling until timeout.
    const startedAt = Date.now()
    const stalledStream = new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(new Uint8Array(64))
      },
    })
    const earlyFail = setup({
      input,
      mediaBucket: {
        async put() {
          throw new Error('R2 permission denied')
        },
      },
      mediaPublicBaseURL: 'https://pub-demo.r2.dev',
      override: (request) => {
        if (request.path === `${agentPath}/artifacts/${artifactID}`) {
          return Response.json({
            id: artifactID,
            org_id: orgID,
            project_id: projectID,
            agent_id: agentID,
            content_type: 'image/png',
            filename: 'chart.png',
            size_bytes: 64,
            created_at: now,
          })
        }
        if (request.path === `${agentPath}/artifacts/${artifactID}/content`) {
          return new Response(stalledStream, {
            status: 200,
            headers: { 'content-type': 'image/png' },
          })
        }
        return undefined
      },
    })
    assert.equal((await earlyFail.webhook(toolCallUpdate(input))).status, 204)
    assert.ok(Date.now() - startedAt < 1_000)
    assert.equal(earlyFail.results()[0]?.json.outcome, 'failed')
    assert.match(earlyFail.results()[0]?.json.content_blocks[0].text, /R2 permission denied/)
  } finally {
    ;(globalThis as { FixedLengthStream?: unknown }).FixedLengthStream = prev
  }
})

test('recover() caps aged ready tool calls processed per tick', async () => {
  const aged = new Date(Date.now() - 12 * 60_000).toISOString()
  const readyCalls = Array.from({ length: 8 }, (_, i) =>
    readyCall({ kind: 'text', text: `Msg ${i}` }, `tcl_${'abcdefgh'[i]}${'a'.repeat(25)}`, aged),
  )
  const byId = new Map(readyCalls.map((call) => [call.id, call]))
  const budgeted = setup({
    input: { kind: 'text', text: 'Msg' },
    readyCalls,
    override: (request) => {
      const id = request.path.split('/').at(-1)
      if (id && byId.has(id) && request.method === 'GET') {
        return Response.json(byId.get(id))
      }
      return undefined
    },
  })
  await budgeted.recover()
  assert.equal(budgeted.results().length, 6)
})

test('ignores passive ACTION taps (links, maps, calendar) while forwarding location shares', async () => {
  const harness = setup({ override: () => assert.fail('no API calls expected for passive ACTION') })

  // 1. Direct ButtonType=ACTION on a URL tap.
  const urlTap = await harness.inbound(
    inboundMessage({
      Body: 'Menu',
      ButtonType: 'ACTION',
      ButtonText: 'Menu',
      ButtonPayload: 'act:Menu',
    }),
  )
  assert.equal(urlTap.status, 200)

  // 2. ACTION indicated only inside ChannelMetadata (calendar or map button).
  const calTap = await harness.inbound(
    inboundMessage({
      Body: 'Add to calendar',
      ButtonText: 'Add to calendar',
      ButtonPayload: 'cal_1',
      ChannelMetadata: JSON.stringify({
        type: 'rcs',
        data: { context: { buttonType: 'ACTION', suggestionResponse: { type: 'ACTION' } } },
      }),
    }),
  )
  assert.equal(calTap.status, 200)

  // 3. act:-prefixed payload even if carrier omits ButtonType.
  const mapTap = await harness.inbound(
    inboundMessage({
      Body: 'Directions',
      ButtonText: 'Directions',
      ButtonPayload: 'act:Directions',
    }),
  )
  assert.equal(mapTap.status, 200)
  assert.equal(harness.requests.length, 0)

  // 4. REQUEST_LOCATION ACTION WITH shared coordinates IS forwarded to Omnara.
  const locationShare = setup()
  const locResp = await locationShare.inbound(
    inboundMessage({
      Body: '',
      ButtonType: 'ACTION',
      ButtonPayload: 'msg:loc',
      Latitude: '37.7749',
      Longitude: '-122.4194',
      Label: 'San Francisco',
    }),
  )
  assert.equal(locResp.status, 200)
  const input = locationShare.requests.find((request) => request.path.endsWith('/inputs'))
  assert.match(
    input?.json.content_blocks[0].text,
    /\[Shared location: 37\.7749, -122\.4194 \(San Francisco\)/,
  )
  assert.ok(locationShare.requests.at(-1)?.path.endsWith('/Typing.json'))
})

test('rejects unsupported RCS media formats (webp, heic, mov, wav) and artifacts over 16 MB before calling Twilio', async () => {
  // Public URLs with unsupported RCS extensions fail validation immediately.
  for (const url of [
    'https://example.com/photo.webp',
    'https://example.com/photo.heic',
    'https://example.com/clip.mov',
    'https://example.com/note.wav',
  ]) {
    const res = await sendTool({ kind: 'media', media_url: url })
    assert.equal(res.twilio().length, 0)
    assert.equal(res.result.outcome, 'failed')
    assert.match(res.result.content_blocks[0].text, /unsupported RCS media extension/)
  }

  // Artifacts with unsupported MIME types or > 16 MB fail on metadata before downloading content or writing to R2.
  const artifactID = 'art_5n6a2bfgik7mv4qtrwz3jehcyd'
  for (const [contentType, filename, sizeBytes, pattern] of [
    ['image/webp', 'photo.webp', 1024, /unsupported RCS media type "image\/webp"/],
    ['image/heic', 'photo.heic', 1024, /unsupported RCS media type "image\/heic"/],
    ['video/quicktime', 'clip.mov', 1024, /unsupported RCS media type "video\/quicktime"/],
    ['audio/wav', 'note.wav', 1024, /unsupported RCS media type "audio\/wav"/],
    ['application/octet-stream', 'blob.bin', 1024, /unsupported RCS media type "application\/octet-stream"/],
    ['image/jpeg', 'huge.jpg', 17 * 1000 * 1000, /exceeds Twilio RCS's 16 MB limit/],
  ] as const) {
    let contentFetched = false
    const input = { kind: 'media', media_url: `/artifacts/${artifactID}` }
    const harness = setup({
      input,
      mediaBucket: { async put() { assert.fail('must not upload rejected artifact') } },
      mediaPublicBaseURL: 'https://pub-demo.r2.dev',
      override: (request) => {
        if (request.path === `${agentPath}/artifacts/${artifactID}`) {
          return Response.json({
            id: artifactID,
            org_id: orgID,
            project_id: projectID,
            agent_id: agentID,
            content_type: contentType,
            filename,
            size_bytes: sizeBytes,
            created_at: now,
          })
        }
        if (request.path === `${agentPath}/artifacts/${artifactID}/content`) {
          contentFetched = true
          return new Response(new Uint8Array([1, 2, 3]), { status: 200 })
        }
        return undefined
      },
    })
    assert.equal((await harness.webhook(toolCallUpdate(input))).status, 204)
    assert.equal(contentFetched, false)
    assert.equal(harness.twilio().length, 0)
    assert.equal(harness.results()[0]?.json.outcome, 'failed')
    assert.match(harness.results()[0]?.json.content_blocks[0].text, pattern)
  }
})

test('forwards iOS RCS link cards from .webloc, binary plist, .url, vCard, and ChannelMetadata', async () => {
  // 1. XML .webloc plist attachment with Apple DTD, &amp; entity, and U+FFFC Body.
  const weblocXML = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>title</key><string>Omnara &amp; Docs</string>
  <key>URL</key><string>https://docs.omnara.com/tools/custom?a=1&amp;b=2</string>
</dict></plist>`
  const webloc = setup({
    override: (request) =>
      request.host === 'api.twilio.com' && request.path === '/media/WEBLOC'
        ? new Response(weblocXML, {
            status: 200,
            headers: {
              'content-type': 'application/xml',
              'content-disposition': 'inline; filename="link.webloc"',
            },
          })
        : undefined,
  })
  await webloc.inbound(
    inboundMessage({
      Body: '\uFFFC',
      NumMedia: '1',
      MediaUrl0: 'https://api.twilio.com/media/WEBLOC',
      MediaContentType0: 'application/xml',
    }),
  )
  // Must decode &amp; and NOT leak http://www.apple.com/DTDs/PropertyList-1.0.dtd.
  assert.equal(
    webloc.requests.find((r) => r.path.endsWith('/inputs'))?.json.content_blocks[0].text,
    '[Shared link (Omnara & Docs): https://docs.omnara.com/tools/custom?a=1&b=2]',
  )

  // 2. Real Apple bplist00 binary plist with apostrophe + trailing '!' URLs and adjacent printable markers.
  const makeBplist = (strings: string[]) => {
    const encoder = new TextEncoder()
    const objects: Uint8Array[] = []
    const offsets: number[] = []
    let cursor = 8
    for (const s of strings) {
      offsets.push(cursor)
      const bytes = encoder.encode(s)
      const obj =
        bytes.length < 15
          ? new Uint8Array([0x50 | bytes.length, ...bytes])
          : new Uint8Array([0x5f, 0x10, bytes.length, ...bytes])
      objects.push(obj)
      cursor += obj.length
    }
    const trailer = new Uint8Array(32)
    trailer[6] = 1
    trailer[7] = 1
    trailer[15] = strings.length
    trailer[31] = cursor
    return new Uint8Array([
      ...encoder.encode('bplist00'),
      ...objects.flatMap((o) => [...o]),
      ...offsets,
      ...trailer,
    ])
  }
  const realBplist = makeBplist([
    "https://en.wikipedia.org/wiki/O'Brien",
    'https://en.wikipedia.org/wiki/Yahoo!',
    'TitleNext',
  ])
  const bplist = setup({
    override: (request) =>
      request.host === 'api.twilio.com' && request.path === '/media/BPLIST'
        ? new Response(realBplist, {
            status: 200,
            headers: { 'content-type': 'application/octet-stream' },
          })
        : undefined,
  })
  await bplist.inbound(
    inboundMessage({
      Body: '',
      NumMedia: '1',
      MediaUrl0: 'https://api.twilio.com/media/BPLIST',
      MediaContentType0: 'application/octet-stream',
    }),
  )
  // Exact-length bplist URLs must not emit a duplicate truncated '/wiki/O' or drop trailing '!'.
  assert.equal(
    bplist.requests.find((r) => r.path.endsWith('/inputs'))?.json.content_blocks[0].text,
    "[Shared link: https://en.wikipedia.org/wiki/O'Brien]\n[Shared link: https://en.wikipedia.org/wiki/Yahoo!]",
  )

  // 2b. HTML preview with unquoted property=og:url, <link rel="canonical"> fallback, and single-pass entity decoding.
  const htmlPreview =
    '<!doctype html><html><head><meta content="https://example.org/a?a=1&#038;b=2" property=og:url>' +
    '<meta content="Write &#38;lt; literally" property=og:title>' +
    '<script src="https://cdn.example.org/app.js"></script></head><body></body></html>'
  const htmlCanonical =
    '<!doctype html><html><head><title>Canonical Post</title>' +
    '<link rel="stylesheet" href="https://cdn.example.org/site.css">' +
    '<link href="https://example.org/post?x=1&amp;y=2" rel=canonical></head></html>'
  const htmlNoOg =
    '<!doctype html><html><head><script src="https://cdn.example.org/app.js"></script></head></html>'
  const htmlHarness = setup({
    override: (request) => {
      if (request.host === 'api.twilio.com' && request.path === '/media/HTML1') {
        return new Response(htmlPreview, { status: 200, headers: { 'content-type': 'text/html' } })
      }
      if (request.host === 'api.twilio.com' && request.path === '/media/HTML2') {
        return new Response(htmlCanonical, { status: 200, headers: { 'content-type': 'text/html' } })
      }
      if (request.host === 'api.twilio.com' && request.path === '/media/HTML3') {
        return new Response(htmlNoOg, { status: 200, headers: { 'content-type': 'text/html' } })
      }
      return undefined
    },
  })
  await htmlHarness.inbound(
    inboundMessage({
      Body: '',
      NumMedia: '3',
      MediaUrl0: 'https://api.twilio.com/media/HTML1',
      MediaContentType0: 'text/html',
      MediaUrl1: 'https://api.twilio.com/media/HTML2',
      MediaContentType1: 'text/html',
      MediaUrl2: 'https://api.twilio.com/media/HTML3',
      MediaContentType2: 'text/html',
    }),
  )
  assert.equal(
    htmlHarness.requests.find((r) => r.path.endsWith('/inputs'))?.json.content_blocks[0].text,
    [
      '[Shared link (Write &lt; literally): https://example.org/a?a=1&b=2]',
      '[Shared link (Canonical Post): https://example.org/post?x=1&y=2]',
      '[Unsupported attachment (text/html): https://api.twilio.com/media/HTML3]',
    ].join('\n'),
  )

  // 3. .url / text/x-url InternetShortcut attachment.
  const shortcut = setup({
    override: (request) =>
      request.host === 'api.twilio.com' && request.path === '/media/URLFILE'
        ? new Response('[InternetShortcut]\r\nURL=https://news.ycombinator.com/item?id=1\r\n', {
            status: 200,
            headers: { 'content-type': 'text/x-url' },
          })
        : undefined,
  })
  await shortcut.inbound(
    inboundMessage({
      Body: 'Check this out',
      NumMedia: '1',
      MediaUrl0: 'https://api.twilio.com/media/URLFILE',
      MediaContentType0: 'text/x-url',
    }),
  )
  assert.equal(
    shortcut.requests.find((r) => r.path.endsWith('/inputs'))?.json.content_blocks[0].text,
    'Check this out\n[Shared link: https://news.ycombinator.com/item?id=1]',
  )

  // 4. Apple Maps place card sent as text/vcard.
  const vcardBody = [
    'BEGIN:VCARD',
    'VERSION:3.0',
    'FN:Nopa',
    'ADR;TYPE=WORK:;;560 Divisadero St;San Francisco;CA;94117;USA',
    'URL:https://maps.apple.com/?ll=37.7749,-122.4376',
    'END:VCARD',
  ].join('\r\n')
  const vcard = setup({
    override: (request) =>
      request.host === 'api.twilio.com' && request.path === '/media/VCF'
        ? new Response(vcardBody, { status: 200, headers: { 'content-type': 'text/vcard' } })
        : undefined,
  })
  await vcard.inbound(
    inboundMessage({
      Body: '',
      NumMedia: '1',
      MediaUrl0: 'https://api.twilio.com/media/VCF',
      MediaContentType0: 'text/vcard',
    }),
  )
  assert.equal(
    vcard.requests.find((r) => r.path.endsWith('/inputs'))?.json.content_blocks[0].text,
    '[Shared card: Nopa — 560 Divisadero St, San Francisco, CA, 94117, USA — https://maps.apple.com/?ll=37.7749,-122.4376]',
  )

  // 5. Link card embedded inside ChannelMetadata when Body is empty (ignores internal Twilio/Google URIs).
  const metaCard = setup()
  await metaCard.inbound(
    inboundMessage({
      Body: '',
      ChannelMetadata: JSON.stringify({
        type: 'rcs',
        data: {
          context: {
            richCard: {
              title: 'Flight deals',
              description: 'Nonstop SFO to NRT',
              url: 'https://flights.example.com/sfo-nrt',
              fileUri: 'https://storage.googleapis.com/internal/thumb.jpg',
            },
          },
        },
      }),
    }),
  )
  assert.equal(
    metaCard.requests.find((r) => r.path.endsWith('/inputs'))?.json.content_blocks[0].text,
    '[Shared link (Flight deals — Nonstop SFO to NRT): https://flights.example.com/sfo-nrt]',
  )
})

test('never emits empty ContentVariables, keeps media URLs literal, and preserves inbound 10 MiB cap for real media', async () => {
  // 1. Optional empty strings (label: "", event_description: "") and literal card media URLs.
  const cardRes = await sendTool({
    kind: 'card',
    card: {
      title: 'Meetup',
      body: 'See you there',
      media_url: 'https://pub-demo.r2.dev/outbound/art_1/pic.png',
      actions: [
        { type: 'view_location', title: 'Map', latitude: 37.77, longitude: -122.43, label: '' },
        {
          type: 'calendar_event',
          title: 'Calendar',
          event_title: 'Meetup',
          event_description: '   ',
          start_time: '2026-12-08T19:30:00-08:00',
          end_time: '2026-12-08T21:00:00-08:00',
        },
      ],
    },
  })
  assert.equal(cardRes.result.outcome, 'succeeded')
  assert.deepEqual(cardRes.content()[0]?.json.types['twilio/card'].media, [
    'https://pub-demo.r2.dev/outbound/art_1/pic.png',
  ])
  const vars = JSON.parse(
    cardRes.messages()[0]?.form?.get('ContentVariables') ?? '{}',
  ) as Record<string, string>
  assert.ok(Object.values(vars).every((v) => v.length > 0))
  assert.equal(cardRes.renderedContent(0)['twilio/card'].actions[0].label, undefined)
  assert.equal(cardRes.renderedContent(0)['twilio/card'].actions[1].eventDescription, undefined)

  // 2. Blank interaction title/body falls back to non-empty ContentVariables.
  const blankInteraction = setup({
    interactions: [
      interaction({
        request: {
          title: '   ',
          questions: [{ prompt: ' ', options: [{ label: 'Yes' }] }],
        },
      }),
    ],
  })
  assert.equal((await blankInteraction.webhook(interactionUpdate('open'))).status, 204)
  const intVars = JSON.parse(
    blankInteraction.messages()[0]?.form?.get('ContentVariables') ?? '{}',
  ) as Record<string, string>
  assert.ok(Object.values(intVars).every((v) => v.length > 0))

  // 3. Omitting MediaContentType0 or sending application/octet-stream for a 300 KiB PDF uses the 10 MiB cap.
  const pdfBytes = new Uint8Array(300 * 1024).fill(0x25)
  const pdfInbound = setup({
    override: (request) => {
      if (request.host === 'api.twilio.com' && request.path === '/media/BIGPDF') {
        return new Response(pdfBytes, {
          status: 200,
          headers: { 'content-type': 'application/pdf', 'content-disposition': 'inline; filename="doc.pdf"' },
        })
      }
      if (request.host === 'api.twilio.com' && request.path === '/media/BIGHTML') {
        return new Response(new Uint8Array(300 * 1024), {
          status: 200,
          headers: { 'content-type': 'text/html' },
        })
      }
      return undefined
    },
  })
  await pdfInbound.inbound(
    inboundMessage({
      Body: 'See attached',
      NumMedia: '2',
      MediaUrl0: 'https://api.twilio.com/media/BIGPDF',
      MediaContentType0: 'application/octet-stream',
      MediaUrl1: 'https://api.twilio.com/media/BIGHTML',
      MediaContentType1: 'text/html',
    }),
  )
  const blocks = pdfInbound.requests.find((r) => r.path.endsWith('/inputs'))?.json.content_blocks
  assert.equal(blocks?.length, 2)
  assert.equal(blocks?.[1]?.media_type, 'application/pdf')
  assert.match(blocks?.[0]?.text, /\[Unsupported attachment \(text\/html\):/)

  // 4. Empty coordinate strings do not coerce to (0, 0), and ChannelMetadata URLs do not hide InteractiveData.
  const edgeCases = setup()
  await edgeCases.inbound(
    inboundMessage({
      Body: 'Link tap',
      ButtonType: 'ACTION',
      ButtonPayload: 'act:Link',
      Latitude: '',
      Longitude: '  ',
      ChannelMetadata: JSON.stringify({ latitude: '', longitude: '' }),
    }),
  )
  assert.equal(edgeCases.requests.length, 0)

  await edgeCases.inbound(
    inboundMessage({
      Body: 'Done',
      InteractiveData: JSON.stringify({ flowResponse: { step: 'ok' } }),
      ChannelMetadata: JSON.stringify({ data: { context: { url: 'https://example.com/meta' } } }),
    }),
  )
  const edgeText = edgeCases.requests.find((r) => r.path.endsWith('/inputs'))?.json.content_blocks[0]
    .text as string
  assert.match(edgeText, /\[Shared link: https:\/\/example\.com\/meta\]/)
  assert.match(edgeText, /\[Interactive data: \{"flowResponse":\{"step":"ok"\}\}\]/)
})
