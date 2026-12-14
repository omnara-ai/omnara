/** @vitest-environment happy-dom */

import { useCurrentOrgMembership } from '@omnara/react'
import {
  type Agent,
  type CurrentOrgMembership,
  type ProjectModelGrantListItem,
  schemas,
  type VisibleProject,
} from '@omnara/sdk'
import { getCurrentOrgMembershipQueryKey, getCurrentUserQueryKey } from '@omnara/sdk/tanstack'
import {
  createControlledPromise,
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import { act } from 'react'
import { beforeEach, expect, it, vi } from 'vitest'

import { AssistantSlot } from '@/components/overview/AssistantSlot'
import { fakeApi, type FakeRoute, jsonResponse, neverResponds } from '@/test/fake-api'
import { currentUser, currentUserOrg, fakeId, projectModelGrant } from '@/test/fixtures'
import { renderIntegration } from '@/test/integration-render'
import { setupTestRoot } from '@/test/react-act'
import { waitForUI } from '@/test/secret-editor'

import { AgentPanel } from './AgentPanel'
import { AgentPanelSetup } from './AgentPanelSetup'
import { useAssistantSetup } from './useAssistantSetup'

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
const grant = projectModelGrant()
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
const membershipPath = `/api/v1/orgs/${org.id}/members/me`
const grantsPath = `/api/v1/orgs/${org.id}/projects/${first.id}/model-grants`
const disconnected: CurrentOrgMembership = {
  org_id: org.id,
  user_id: fakeId('usr'),
  role: org.role,
  created_at: timestamp,
  assistant: null,
  assistant_setup_pending: false,
  welcome_pending: false,
}
const dom = setupTestRoot()
let membership: CurrentOrgMembership
let grants: ProjectModelGrantListItem[]
let visible: VisibleProject[]

beforeEach(() => {
  sessionStorage.clear()
  grants = [grant]
  visible = projects
  membership = disconnected
})

function connectedTo(project: VisibleProject): CurrentOrgMembership {
  return {
    ...disconnected,
    assistant: { agent_id: agent.id, project_id: project.id },
  }
}

async function render(
  routes: FakeRoute[],
  role = org.role,
  surface: 'form' | 'panel' | 'overview' = 'form',
) {
  const api = fakeApi([
    ...routes,
    {
      method: 'GET',
      path: `/api/v1/orgs/${org.id}/agents`,
      respond: () => jsonResponse({ data: [], next_cursor: null }),
    },
    {
      method: 'GET',
      path: membershipPath,
      respond: () => jsonResponse(membership),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${org.id}/projects`,
      respond: () => jsonResponse({ data: visible, next_cursor: null }),
    },
    {
      method: 'GET',
      path: grantsPath,
      respond: () => jsonResponse({ data: grants, next_cursor: null }),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${org.id}/model-provider-configs`,
      respond: () => jsonResponse({ data: [], next_cursor: null }),
    },
  ])
  const { client, cache, rerender } = renderIntegration(dom.root, api, null)
  const membershipKey = getCurrentOrgMembershipQueryKey({ client, path: { orgID: org.id } })
  cache.setQueryData(membershipKey, membership)
  function Harness() {
    const query = useCurrentOrgMembership(org.id)
    const actions = useAssistantSetup(org.id, query.data)
    return query.data == null ? null : (
      <AgentPanelSetup org={{ ...org, role }} membership={query.data} actions={actions} />
    )
  }
  if (surface !== 'form') {
    const overview = surface === 'overview'
    const path = overview ? '/' : '/agents'
    cache.setQueryData(getCurrentUserQueryKey({ client }), currentUser([org]))
    const root = createRootRoute({
      component: () => <AgentPanel org={org}>{overview && <AssistantSlot />}</AgentPanel>,
    })
    const router = createRouter({
      history: createMemoryHistory({ initialEntries: [path] }),
      routeTree: root.addChildren([createRoute({ getParentRoute: () => root, path })]),
    })
    rerender(<RouterProvider router={router} />)
    await act(() => router.load())
    await click(button(overview ? 'Set up assistant' : 'Assistant'))
    await act(() => vi.dynamicImportSettled())
  } else rerender(<Harness />)
  return { ...api, cache, membershipKey }
}

async function click(element: Element | null | undefined) {
  if (!(element instanceof HTMLElement)) throw new Error('Missing clickable element')
  await act(async () => {
    element.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
}

function button(label: string) {
  return [...dom.container.querySelectorAll('button')].find(
    (element) => element.textContent.trim() === label,
  )
}

it.each([
  { result: 'empty', status: 200 },
  { result: 'access denied', status: 403 },
])('keeps setup available during provisioning and stops polling on $result', async ({ status }) => {
  vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
  try {
    membership = { ...disconnected, assistant_setup_pending: true }
    const api = await render([
      {
        method: 'GET',
        path: membershipPath,
        respond: () =>
          status === 200
            ? jsonResponse(disconnected)
            : jsonResponse({ error: 'Access denied' }, status),
      },
    ])
    await waitForUI(() => {
      expect(dom.container.querySelector('[role="status"]')?.textContent).toBe(
        'Setting up your default assistant…',
      )
      expect(button('Create assistant')?.disabled).toBe(false)
    })
    const reads = () => api.requestsTo('GET', membershipPath)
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

it('keeps creation pending across reopening and retries a lost response with the original key', async () => {
  const firstPost = createControlledPromise<Response>()
  let createsStarted = 0
  const api = await render(
    [
      {
        method: 'POST',
        path: createPath,
        respond: () =>
          ++createsStarted === 1 ? firstPost : jsonResponse({ agent_id: fakeId('agt') }),
      },
    ],
    org.role,
    'panel',
  )
  await waitForUI(() => {
    expect(document.getElementById('panel-project')?.textContent).toContain('Default')
    expect(button('Create assistant')?.disabled).toBe(false)
  })
  async function reopen() {
    await click(dom.container.querySelector('[aria-label="Close assistant"]'))
    await waitForUI(() => {
      expect(button('Create assistant')).toBeUndefined()
    })
    await click(button('Assistant'))
  }
  await click(button('Create assistant'))
  await waitForUI(() => {
    expect(createsStarted).toBe(1)
  })
  await reopen()
  await waitForUI(() => {
    expect(button('Create assistant')?.disabled).toBe(true)
  })
  await act(async () => {
    firstPost.resolve(
      jsonResponse({ code: 'service_unavailable', error: 'Temporarily offline' }, 503),
    )
    await firstPost
  })
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Temporarily offline')
  })
  await reopen()
  await waitForUI(() => {
    expect(button('Create assistant')?.disabled).toBe(false)
  })
  await click(button('Create assistant'))
  const creates = () => api.requestsTo('POST', createPath)
  await waitForUI(() => {
    expect(creates()).toHaveLength(2)
  })
  const [original, retry] = creates()
  const firstKey = original?.headers.get('Idempotency-Key')
  expect(firstKey).toBeTruthy()
  expect(retry?.headers.get('Idempotency-Key')).toBe(firstKey)
  for (const request of creates()) {
    expect(schemas.zCreateAssistantAgentRequest.parse(request.body)).toEqual({
      project_id: first.id,
      model_id: grant.model.id,
    })
  }
  await waitForUI(() => {
    expect(button('Create assistant')?.disabled).toBe(false)
  })
  await click(button('Create assistant'))
  await waitForUI(() => {
    expect(creates()).toHaveLength(3)
  })
  expect(creates()[2]?.headers.get('Idempotency-Key')).not.toBe(firstKey)
})

it('creates and connects an assistant using the first tool-capable model on a later grant page', async () => {
  visible = [first]
  const plainModel = projectModelGrant({ id: `mdl_${'b'.repeat(26)}`, supports_tools: false })
  const api = await render([
    {
      method: 'GET',
      path: grantsPath,
      respond: ({ url }) =>
        url.searchParams.get('cursor') === 'later'
          ? jsonResponse({ data: [grant], next_cursor: null })
          : jsonResponse({ data: [plainModel], next_cursor: 'later' }),
    },
    {
      method: 'POST',
      path: createPath,
      respond: () => {
        membership = connectedTo(first)
        return jsonResponse({ agent_id: agent.id })
      },
    },
  ])
  await waitForUI(() => {
    expect(button('Create assistant')?.disabled).toBe(false)
  })
  await click(button('Create assistant'))
  await waitForUI(() => {
    expect(button('Disconnect')?.disabled).toBe(false)
    expect(api.requestsTo('GET', membershipPath)).toHaveLength(1)
  })
  expect(api.requestsTo('POST', createPath).map(({ body }) => body)).toEqual([
    { project_id: first.id, model_id: grant.model.id },
  ])
})

it.each([
  { pending: false, models: [grant], action: 'Create assistant', status: undefined },
  { pending: false, models: [], action: 'Add a model', status: undefined },
  {
    pending: true,
    models: [],
    action: 'Add a model',
    status: 'Setting up your default assistant…',
  },
] as const)(
  'shows the sole project and "$action" (automatic setup pending: $pending)',
  async ({ pending, models, action, status }) => {
    grants = [...models]
    visible = [first]
    membership = { ...disconnected, assistant_setup_pending: pending }
    const api = await render([], 'admin')
    await waitForUI(() => {
      expect(document.getElementById('panel-project')?.textContent).toContain(first.name)
      expect(button(action)?.disabled).toBe(false)
    })
    if (models.length > 0)
      expect(document.getElementById('panel-model')?.textContent).toContain(grant.model.name)
    else expect(button('Create assistant')).toBeUndefined()
    expect(dom.container.querySelector('[role="status"]')?.textContent).toBe(status)
    if (action === 'Add a model' && !pending) {
      await click(button(action))
      await waitForUI(() => {
        expect(document.getElementById('panel-project')).toBeNull()
        expect(button('Add provider')).toBeDefined()
        expect(document.querySelector('[role="dialog"]')).toBeNull()
      })
      visible = [second, first]
      await act(() => api.cache.refetchQueries({ type: 'active' }))
      await click(button('Cancel'))
      expect(document.getElementById('panel-project')?.textContent).toContain(first.name)
      expect(button(action)?.disabled).toBe(false)
    }
  },
)

it('keeps setup private after a denial even if creation finishes late', async () => {
  const create = createControlledPromise<Response>()
  let denied = true
  const api = await render(
    [
      { method: 'POST', path: createPath, respond: () => create },
      {
        method: 'GET',
        path: membershipPath,
        respond: () => (denied ? jsonResponse({ error: 'Denied' }, 403) : neverResponds()),
      },
    ],
    org.role,
    'overview',
  )
  await waitForUI(() => {
    expect(button('Create assistant')?.disabled).toBe(false)
  })
  await click(button('Create assistant'))
  await act(() => api.cache.refetchQueries({ queryKey: api.membershipKey }))
  await waitForUI(() => {
    expect(document.getElementById('panel-project')).toBeNull()
  })
  denied = false
  await act(async () => {
    create.resolve(jsonResponse({ agent_id: agent.id }))
    await create
  })
  await waitForUI(() => {
    expect(api.requestsTo('GET', membershipPath)).toHaveLength(2)
    expect(dom.container.textContent).toContain('Finishing setup…')
  })
  expect(document.getElementById('panel-project')).toBeNull()
})

it('does not open chat when another tab selects a previously unconfirmed creation', async () => {
  const api = await render(
    [{ method: 'POST', path: createPath, respond: () => jsonResponse({ agent_id: agent.id }) }],
    org.role,
    'overview',
  )
  await waitForUI(() => {
    expect(button('Create assistant')?.disabled).toBe(false)
  })
  await click(button('Create assistant'))
  await waitForUI(() => {
    expect(api.requestsTo('GET', membershipPath)).toHaveLength(1)
    expect(button('Create assistant')?.disabled).toBe(false)
  })
  membership = connectedTo(first)
  await act(() => api.cache.refetchQueries({ queryKey: api.membershipKey }))
  await waitForUI(() => {
    expect(button('Create assistant')).toBeUndefined()
  })
  expect(dom.container.querySelector('dialog')?.open).toBe(false)
})

it('leaves paginated setup lists idle after the Overview card closes', async () => {
  const path = `/api/v1/orgs/${org.id}/agents`
  const api = await render(
    [
      {
        method: 'GET',
        path,
        respond: ({ url }) =>
          url.searchParams.has('cursor')
            ? jsonResponse({ data: [agent], next_cursor: null })
            : jsonResponse({ data: [], next_cursor: 'next' }),
      },
    ],
    org.role,
    'overview',
  )
  await waitForUI(() => {
    expect(button('Load more assistants')).toBeDefined()
  })
  await click(button('Load more assistants'))
  await waitForUI(() => {
    expect(dom.container.textContent).toContain(agent.name)
  })
  await click(button('Close'))
  await act(() => api.cache.invalidateQueries())
  expect(api.requestsTo('GET', path)).toHaveLength(2)
  expect(api.requestsTo('GET', grantsPath)).toHaveLength(1)
})

it('shows existing assistants loading while creation stays available', async () => {
  await render([{ method: 'GET', path: `/api/v1/orgs/${org.id}/agents`, respond: neverResponds }])
  await waitForUI(() => {
    expect(dom.container.querySelector('[aria-label="Connect existing"]')?.textContent).toContain(
      'Loading assistants…',
    )
    expect(button('Create assistant')?.disabled).toBe(false)
  })
})

it('prompts an operator without org management to request a model grant', async () => {
  grants = []
  await render([])
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Ask an admin to share a model')
  })
  expect(button('Add a model')).toBeUndefined()
})

it('clears a failed creation after connecting to an assistant from another project', async () => {
  const projectPath = `/api/v1/orgs/${org.id}/projects/${second.id}`
  const failure = 'Create failed'
  const pending = createControlledPromise<Response>()
  let createsStarted = 0
  const offline = () => jsonResponse({ code: 'service_unavailable', error: failure }, 503)
  const api = await render(
    [
      {
        method: 'POST',
        path: createPath,
        respond: () => (++createsStarted === 2 ? pending : offline()),
      },
      { method: 'GET', path: projectPath, respond: () => jsonResponse(second) },
      { method: 'GET', path: `${projectPath}/agents/${agent.id}`, respond: neverResponds },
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
        path: membershipPath,
        respond: () => {
          membership = connectedTo(second)
          return jsonResponse(membership)
        },
      },
    ],
    org.role,
    'panel',
  )
  const selected = () =>
    [...dom.container.querySelectorAll('button')].find((item) =>
      item.textContent.includes(agent.id),
    )
  await waitForUI(() => {
    expect(selected()?.textContent).toContain('Second')
    expect(button('Create assistant')?.disabled).toBe(false)
  })
  const alert = () => dom.container.querySelector('[role="alert"]')?.textContent
  await click(button('Create assistant'))
  await waitForUI(() => {
    expect(alert()).toBe(failure)
  })
  await click(selected())
  await waitForUI(() => {
    expect(api.requestsTo('PATCH', membershipPath).map((req) => req.body)).toEqual([
      { assistant_agent_id: agent.id },
    ])
  })
  await click(dom.container.querySelector('[aria-label="Assistant settings"]'))
  await click(button('Create new'))
  await waitForUI(() => {
    expect(button('Create assistant')?.disabled).toBe(false)
    expect(alert()).toBeUndefined()
  })
  await click(button('Create assistant'))
  await waitForUI(() => {
    const creates = api.requestsTo('POST', createPath)
    expect(creates).toHaveLength(2)
    expect(creates[1]?.headers.get('Idempotency-Key')).not.toBe(
      creates[0]?.headers.get('Idempotency-Key'),
    )
  })
  membership = disconnected
  await act(() => api.cache.refetchQueries({ queryKey: api.membershipKey }))
  await waitForUI(() => {
    expect(dom.container.querySelector('[aria-label="Assistant settings"]')).toBeNull()
    expect(button('Create assistant')?.disabled).toBe(true)
  })
  await act(async () => {
    pending.resolve(offline())
    await pending
  })
  await waitForUI(() => {
    expect(button('Create assistant')?.disabled).toBe(false)
    expect(alert()).toBeUndefined()
  })
})

it('reports only the action in flight when creating then connecting both fail, and replays the same creation', async () => {
  const otherModel = projectModelGrant({ id: `mdl_${'b'.repeat(26)}`, name: 'Another model' })
  grants = [grant, otherModel]
  const offline = (error: string) => jsonResponse({ code: 'service_unavailable', error }, 503)
  const connecting = createControlledPromise<Response>()
  const retrying = createControlledPromise<Response>()
  let creates = 0
  const routes: FakeRoute[] = [
    {
      method: 'GET',
      path: `/api/v1/orgs/${org.id}/agents`,
      respond: () => jsonResponse({ data: [agent], next_cursor: null }),
    },
    {
      method: 'POST',
      path: createPath,
      respond: () => (++creates === 1 ? offline('Create failed') : retrying),
    },
    { method: 'PATCH', path: membershipPath, respond: () => connecting },
  ]
  const api = await render(routes, 'admin')
  const alert = () => dom.container.querySelector('[role="alert"]')?.textContent
  await waitForUI(() => {
    expect(button('Create assistant')?.disabled).toBe(false)
  })
  await click(button('Create assistant'))
  await waitForUI(() => {
    expect(alert()).toBe('Create failed')
  })
  grants = []
  await act(() => api.cache.refetchQueries({ type: 'active' }))
  await waitForUI(() => {
    expect(button('Add a model')?.disabled).toBe(false)
  })
  await click(button('Add a model'))
  expect(alert()).toBeUndefined()
  await click(button('Cancel'))
  grants = [otherModel]
  await act(() => api.cache.refetchQueries({ type: 'active' }))
  await waitForUI(() => {
    expect(document.getElementById('panel-model')?.textContent).toContain('Choose model')
  })
  grants = [otherModel, grant]
  await act(() => api.cache.refetchQueries({ type: 'active' }))
  await waitForUI(() => {
    expect(document.getElementById('panel-model')?.textContent).toContain(grant.model.name)
    expect(alert()).toBe('Create failed')
  })
  visible = [second, first]
  await act(() => api.cache.refetchQueries({ type: 'active' }))
  await waitForUI(() => {
    expect(document.getElementById('panel-project')?.textContent).toContain(first.name)
  })
  await click(dom.container.querySelector('[aria-label="Connect existing"] button'))
  await waitForUI(() => {
    expect(button('Create assistant')?.disabled).toBe(true)
    expect(alert()).toBeUndefined()
  })
  connecting.resolve(offline('Connect failed'))
  await waitForUI(() => {
    expect(alert()).toBe('Connect failed')
  })
  await click(button('Create assistant'))
  const createsSent = () => api.requestsTo('POST', createPath)
  await waitForUI(() => {
    expect(createsSent()).toHaveLength(2)
    expect(alert()).toBeUndefined()
  })
  const [original, retry] = createsSent()
  expect(retry?.headers.get('Idempotency-Key')).toBe(original?.headers.get('Idempotency-Key'))
  retrying.resolve(offline('Create failed again'))
  await waitForUI(() => {
    expect(alert()).toBe('Create failed again')
  })
})

it('shares settings pending state and shows a failed disconnect before allowing a retry', async () => {
  membership = connectedTo(first)
  const pending = createControlledPromise<Response>()
  let calls = 0
  const api = await render([
    {
      method: 'PATCH',
      path: membershipPath,
      respond: () => {
        if (++calls === 1) return pending
        membership = disconnected
        return jsonResponse(membership)
      },
    },
  ])
  await click(button('Disconnect'))
  await waitForUI(() => {
    expect(button('Disconnect')?.disabled).toBe(true)
    expect(button('Create new')?.disabled).toBe(true)
  })
  await act(async () => {
    pending.resolve(jsonResponse({ code: 'service_unavailable', error: 'Try again' }, 503))
    await pending
  })
  await waitForUI(() => {
    expect(dom.container.querySelector('[role="alert"]')?.textContent).toBe('Try again')
    expect(button('Disconnect')?.disabled).toBe(false)
  })
  await click(button('Disconnect'))
  await waitForUI(() => {
    expect(membership.assistant).toBeNull()
    expect(button('Disconnect')).toBeUndefined()
    expect(dom.container.querySelector('[role="alert"]')).toBeNull()
  })
  expect(api.requestsTo('PATCH', membershipPath).map(({ body }) => body)).toEqual([
    { assistant_agent_id: null },
    { assistant_agent_id: null },
  ])
})
