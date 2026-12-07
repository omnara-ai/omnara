/** @vitest-environment happy-dom */

import { OmnaraClientProvider, useAgentPanel } from '@omnara/react'
import {
  type Agent,
  type AgentPanel,
  createOmnaraClient,
  type ProjectModelGrantListItem,
  schemas,
  type VisibleProject,
} from '@omnara/sdk'
import { getAgentPanelQueryKey } from '@omnara/sdk/tanstack'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act } from 'react'
import { beforeEach, expect, it, vi } from 'vitest'

import { fakeApi, type FakeRoute, jsonResponse } from '@/test/fake-api'
import { currentUserOrg, fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'
import { waitForUI } from '@/test/secret-editor'

import { AgentPanelSetup } from './AgentPanelSetup'

const org = currentUserOrg({ id: fakeId('org'), name: 'Team', role: 'member' })
const timestamp = '2026-01-01T00:00:00Z'
const first: VisibleProject = {
  id: fakeId('proj'),
  org_id: org.id,
  name: 'Default',
  created_at: timestamp,
  updated_at: timestamp,
  access: { can_read: true, can_manage: true, can_manage_access: true, can_operate: true },
}
const second: VisibleProject = { ...first, id: `proj_${'b'.repeat(26)}`, name: 'Second' }
const projects = [first, second]
const grant: ProjectModelGrantListItem = {
  grant: {
    id: fakeId('pmog'),
    org_id: org.id,
    project_id: first.id,
    configured_model_id: fakeId('mdl'),
    supported_reasoning_efforts: [],
    input_modalities: [],
    output_modalities: [],
    created_at: timestamp,
    updated_at: timestamp,
  },
  model: {
    id: fakeId('mdl'),
    org_id: org.id,
    model_provider_config_id: fakeId('mpc'),
    name: 'tool-model',
    provider_config: 'openrouter',
    provider_model_slug: 'tool-model',
    created_at: timestamp,
    updated_at: timestamp,
  },
  effective_reasoning: {
    supports_reasoning: false,
    default_reasoning_effort: '',
    supported_reasoning_efforts: [],
  },
  supports_tools: true,
}
const agent = {
  id: fakeId('agt'),
  name: 'Shared assistant',
  org_id: org.id,
  project_id: second.id,
  state: 'active',
  created_at: timestamp,
  updated_at: timestamp,
} satisfies Agent
const createPath = `/api/v1/orgs/${org.id}/assistant-agents`
const dom = setupTestRoot()
let panel: AgentPanel
let grants: ProjectModelGrantListItem[]
let visible: VisibleProject[]

beforeEach(() => {
  grants = [grant]
  visible = projects
  panel = { state: 'empty' }
})

async function render(routes: FakeRoute[], role = org.role) {
  const api = fakeApi([
    ...routes,
    {
      method: 'GET',
      path: `/api/v1/orgs/${org.id}/agents`,
      respond: () => jsonResponse({ data: [], next_cursor: null }),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${org.id}/me/agent-panel`,
      respond: () => jsonResponse(panel),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${org.id}/projects`,
      respond: () => jsonResponse({ data: visible, next_cursor: null }),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${org.id}/projects/${first.id}/model-grants`,
      respond: () => jsonResponse({ data: grants, next_cursor: null }),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${org.id}/model-provider-configs`,
      respond: () => jsonResponse({ data: [], next_cursor: null }),
    },
  ])
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', maxRetries: 0 })
  const createHeaders: Headers[] = []
  client.setConfig({
    fetch: (input, init) => {
      const req = new Request(input, init)
      if (req.method === 'POST' && new URL(req.url).pathname === createPath)
        createHeaders.push(req.headers)
      return api.fetch(req)
    },
  })
  const cache = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  })
  cache.setQueryData(getAgentPanelQueryKey({ client, path: { orgID: org.id } }), panel)
  function Harness() {
    const query = useAgentPanel(org.id)
    return query.data == null ? null : (
      <AgentPanelSetup org={{ ...org, role }} panel={query.data} docked={false} />
    )
  }
  await act(async () => {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={cache}>
          <Harness />
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
  return { api, createHeaders }
}

async function click(element: Element | null | undefined) {
  if (!(element instanceof HTMLElement)) throw new Error('Missing clickable element')
  await act(async () => {
    element.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
}

function button(label: string, last = false) {
  const matches = [...dom.container.querySelectorAll('button')].filter(
    (element) => element.textContent.trim() === label,
  )
  return last ? matches.at(-1) : matches[0]
}

it.each([
  { result: 'empty', status: 200 },
  { result: 'access denied', status: 403 },
])('keeps setup available during provisioning and stops polling on $result', async ({ status }) => {
  vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
  try {
    panel = { state: 'provisioning' }
    const path = `/api/v1/orgs/${org.id}/me/agent-panel`
    const { api } = await render([
      {
        method: 'GET',
        path,
        respond: () =>
          status === 200
            ? jsonResponse({ state: 'empty' })
            : jsonResponse({ error: 'Access denied' }, status),
      },
    ])
    await waitForUI(() => {
      expect(dom.container.querySelector('[role="status"]')?.textContent).toBe(
        'Setting up your default assistant…',
      )
      expect(button('Create assistant')?.disabled).toBe(false)
    })
    const reads = () => api.requestsTo('GET', path)
    expect(reads()).toHaveLength(0)
    await act(() => vi.advanceTimersByTimeAsync(5_000))
    await waitForUI(() => {
      expect(reads()).toHaveLength(1)
    })
    await act(() => vi.advanceTimersByTimeAsync(15_000))
    expect(reads()).toHaveLength(1)
  } finally {
    vi.useRealTimers()
  }
})

it('starts on creation in the active organization with launch permission and replays the same creation after losing its response', async () => {
  let calls = 0
  const { api, createHeaders } = await render([
    {
      method: 'POST',
      path: createPath,
      respond: () => {
        calls++
        if (calls === 1) {
          return jsonResponse({ code: 'service_unavailable', error: 'Temporarily offline' }, 503)
        }
        return jsonResponse({ agent_id: fakeId('agt'), panel })
      },
    },
  ])
  expect(document.getElementById('panel-organization')).toBeNull()
  await waitForUI(() => {
    expect(document.getElementById('panel-project')?.textContent).toContain('Default')
    expect(button('Create assistant', true)?.disabled).toBe(false)
  })
  await click(button('Create assistant', true))
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Temporarily offline')
  })
  await click(button('Create assistant', true))
  await waitForUI(() => {
    expect(api.requestsTo('POST', createPath)).toHaveLength(2)
  })
  const bodies = api
    .requestsTo('POST', createPath)
    .map((request) => schemas.zCreateAssistantAgentRequest.parse(request.body))
  const firstKey = createHeaders[0]?.get('Idempotency-Key')
  expect(firstKey).toBeTruthy()
  expect(createHeaders[1]?.get('Idempotency-Key')).toBe(firstKey)
  await waitForUI(() => {
    expect(button('Create assistant', true)?.disabled).toBe(false)
  })
  await click(button('Create assistant', true))
  await waitForUI(() => {
    expect(createHeaders).toHaveLength(3)
  })
  expect(createHeaders[2]?.get('Idempotency-Key')).not.toBe(firstKey)
  expect(bodies).toEqual(
    Array.from({ length: 2 }, () => ({
      project_id: first.id,
      model_id: grant.model.id,
    })),
  )
})

it.each([
  { state: 'empty', models: [grant], action: 'Create assistant', status: undefined },
  { state: 'empty', models: [], action: 'Add a model', status: undefined },
  {
    state: 'provisioning',
    models: [],
    action: 'Add a model',
    status: 'Setting up your default assistant…',
  },
  {
    state: 'unavailable',
    models: [],
    action: 'Add a model',
    status: 'Your selected assistant is unavailable.',
  },
] as const)(
  'offers only "$action" in the sole project while $state',
  async ({ state, models, action, status }) => {
    grants = [...models]
    visible = [first]
    panel = { state }
    await render([], 'admin')
    await waitForUI(() => {
      expect(
        [...dom.container.querySelectorAll('button')].map((item) => item.textContent.trim()),
      ).toEqual([action])
      expect(button(action)?.disabled).toBe(false)
    })
    expect(dom.container.querySelector('h2')?.textContent).toBe('Set up your assistant')
    expect(dom.container.querySelector('[role="status"]')?.textContent).toBe(status)
  },
)

it('prompts an operator without org management to request a model grant', async () => {
  grants = []
  await render([])
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Ask an admin to share a model')
  })
  expect(button('Add a model')).toBeUndefined()
})

it('selects an existing assistant from another project in the same org', async () => {
  const path = `/api/v1/orgs/${org.id}/me/agent-panel`
  const { api } = await render([
    {
      method: 'GET',
      path: `/api/v1/orgs/${org.id}/agents`,
      respond: ({ url }) => {
        expect(url.searchParams.get('omnara_assistants_only')).toBe('true')
        return jsonResponse({ data: [agent], next_cursor: null })
      },
    },
    {
      method: 'PATCH',
      path,
      respond: () =>
        jsonResponse({
          state: 'ready',
          selection: {
            agent_id: agent.id,
            name: agent.name,
            can_operate: true,
            scope: {
              org_id: org.id,
              org_name: org.name,
              project_id: second.id,
              project_name: second.name,
            },
          },
        }),
    },
  ])
  const selected = () =>
    [...dom.container.querySelectorAll('button')].find((item) =>
      item.textContent.includes(agent.id),
    )
  await waitForUI(() => {
    expect(selected()?.textContent).toContain('Second')
  })
  await click(selected())
  await waitForUI(() => {
    expect(api.requestsTo('PATCH', path).map((req) => req.body)).toEqual([{ agent_id: agent.id }])
  })
})

it('reports only the action in flight when creating then connecting both fail, and replays the same creation', async () => {
  const offline = (error: string) => jsonResponse({ code: 'service_unavailable', error }, 503)
  let finish!: (response: Response) => void
  const held = () =>
    new Promise<Response>((resolve) => {
      finish = resolve
    })
  const settle = (response: Response) =>
    act(async () => {
      finish(response)
      await Promise.resolve()
    })
  let creates = 0
  const { createHeaders } = await render([
    {
      method: 'GET',
      path: `/api/v1/orgs/${org.id}/agents`,
      respond: () => jsonResponse({ data: [agent], next_cursor: null }),
    },
    {
      method: 'POST',
      path: createPath,
      respond: () => (++creates === 1 ? offline('Create failed') : held()),
    },
    { method: 'PATCH', path: `/api/v1/orgs/${org.id}/me/agent-panel`, respond: held },
  ])
  const alert = () => dom.container.querySelector('[role="alert"]')?.textContent
  await waitForUI(() => {
    expect(button('Create assistant')?.disabled).toBe(false)
  })
  await click(button('Create assistant'))
  await waitForUI(() => {
    expect(alert()).toBe('Create failed')
  })
  await click(dom.container.querySelector('[aria-label="Connect existing"] button'))
  await waitForUI(() => {
    expect(button('Create assistant')?.disabled).toBe(true)
    expect(alert()).toBeUndefined()
  })
  await settle(offline('Connect failed'))
  await waitForUI(() => {
    expect(alert()).toBe('Connect failed')
  })
  await click(button('Create assistant'))
  await waitForUI(() => {
    expect(createHeaders).toHaveLength(2)
    expect(alert()).toBeUndefined()
  })
  expect(createHeaders[1]?.get('Idempotency-Key')).toBe(createHeaders[0]?.get('Idempotency-Key'))
  await settle(offline('Create failed again'))
  await waitForUI(() => {
    expect(alert()).toBe('Create failed again')
  })
})

it('shares settings pending state and shows a failed disconnect before allowing a retry', async () => {
  panel = {
    ...panel,
    state: 'ready',
    selection: {
      agent_id: fakeId('agt'),
      name: 'Connected agent',
      can_operate: true,
      scope: {
        org_id: org.id,
        org_name: org.name,
        project_id: first.id,
        project_name: first.name,
      },
    },
  }
  let finish!: (response: Response) => void
  const pending = new Promise<Response>((resolve) => {
    finish = resolve
  })
  let calls = 0
  const { api } = await render([
    {
      method: 'PATCH',
      path: `/api/v1/orgs/${org.id}/me/agent-panel`,
      respond: () => {
        if (++calls === 1) return pending
        panel = { state: 'empty' }
        return jsonResponse(panel)
      },
    },
  ])
  await click(button('Disconnect'))
  await waitForUI(() => {
    expect(button('Disconnect')?.disabled).toBe(true)
    expect(button('Create new')?.disabled).toBe(true)
  })
  await act(async () => {
    finish(jsonResponse({ code: 'service_unavailable', error: 'Try again' }, 503))
    await Promise.resolve()
  })
  await waitForUI(() => {
    expect(dom.container.querySelector('[role="alert"]')?.textContent).toBe('Try again')
    expect(button('Disconnect')?.disabled).toBe(false)
  })
  await click(button('Disconnect'))
  await waitForUI(() => {
    expect(panel.selection).toBeUndefined()
    expect(button('Disconnect')).toBeUndefined()
    expect(dom.container.querySelector('[role="alert"]')).toBeNull()
  })
  expect(
    api.requestsTo('PATCH', `/api/v1/orgs/${org.id}/me/agent-panel`).map(({ body }) => body),
  ).toEqual([{ agent_id: null }, { agent_id: null }])
})
