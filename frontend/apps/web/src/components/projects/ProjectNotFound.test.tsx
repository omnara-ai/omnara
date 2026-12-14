/** @vitest-environment happy-dom */

import { OmnaraClientProvider, useAgent } from '@omnara/react'
import { createOmnaraClient } from '@omnara/sdk'
import { getCurrentUserQueryKey, listVisibleProjectsInfiniteQueryKey } from '@omnara/sdk/tanstack'
import {
  focusManager,
  onlineManager,
  QueryClient,
  QueryClientProvider,
} from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  Outlet,
  RouterProvider,
  useParams,
} from '@tanstack/react-router'
import { act, Suspense } from 'react'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'

import { ActiveOrgProvider } from '@/components/active-org/ActiveOrgProvider'
import { ProjectPageFrame } from '@/components/projects/ProjectPageFrame'
import { useActiveOrg } from '@/lib/use-active-org'
import { RootError } from '@/routes/RootError'
import { fakeApi, jsonResponse, type JsonValue, neverResponds } from '@/test/fake-api'
import { currentUser, currentUserOrg, fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'
import { button, waitForUI } from '@/test/secret-editor'

const acme = currentUserOrg({ id: `org_${'a'.repeat(26)}`, name: 'Acme' })
const beta = currentUserOrg({ id: `org_${'b'.repeat(26)}`, name: 'Beta' })
const gamma = currentUserOrg({ id: `org_${'c'.repeat(26)}`, name: 'Gamma' })
const otherOrgs = ['c', 'd', 'e', 'f'].map((id) => currentUserOrg({ id: `org_${id.repeat(26)}` }))
const timestamp = '2026-01-01T00:00:00Z'
const project = {
  id: `proj_${'p'.repeat(26)}`,
  org_id: beta.id,
  name: 'Launch',
  access: { can_read: true, can_manage: true, can_manage_access: true, can_operate: true },
  created_at: timestamp,
  updated_at: timestamp,
}
const agent = {
  id: fakeId('agt'),
  project_id: project.id,
  name: 'launch-alerts',
  state: 'active',
  created_at: timestamp,
  updated_at: timestamp,
}
const overviewPath = `/projects/${project.id}`
const agentPath = `/projects/${project.id}/agents/${agent.id}`
const lookupPath = (org: { id: string }) => `/api/v1/orgs/${org.id}/projects/${project.id}`

const dom = setupTestRoot()
let hanging: { id: string }[] = []
let gone: { id: string }[] = []

beforeEach(() => {
  hanging = []
  gone = []
})

afterEach(() => {
  vi.useRealTimers()
  focusManager.setFocused(undefined)
  onlineManager.setOnline(true)
})

function AgentDetail() {
  const { activeOrg } = useActiveOrg()
  const { projectId = '', agentId = '' } = useParams({ strict: false })
  const { data } = useAgent(activeOrg.id, projectId, agentId)
  return <p>{data.agent.name}</p>
}

async function renderAt(
  path: string,
  {
    owner = beta,
    orgs = [acme, beta, gamma],
    cachedList,
  }: {
    owner?: { id: string } | null
    orgs?: (typeof acme)[]
    cachedList?: {
      org: typeof acme
      cursor?: string | null
      delayMs?: number
      errorStatus?: number
    }
  } = {},
) {
  window.localStorage.setItem('omnara-active-org', acme.id)
  const me = currentUser(orgs)
  const api = fakeApi([
    { method: 'GET', path: '/api/v1/me', respond: () => jsonResponse(me) },
    ...orgs.flatMap((org) => {
      const owns = org.id === owner?.id
      const ownerOnly = (body: JsonValue) =>
        owns && !gone.includes(org)
          ? jsonResponse(body)
          : jsonResponse({ code: 'not_found', error: 'not found' }, 404)
      return [
        {
          method: 'GET',
          path: `/api/v1/orgs/${org.id}/projects`,
          respond: async () => {
            if (cachedList?.org === org) {
              if (cachedList.delayMs) {
                await new Promise((resolve) => setTimeout(resolve, cachedList.delayMs))
              }
              if (cachedList.errorStatus)
                return jsonResponse({ error: 'Failed to load projects' }, cachedList.errorStatus)
            }
            return jsonResponse({
              data: owns ? [{ ...project, org_id: org.id }] : [],
              next_cursor: null,
            })
          },
        },
        {
          method: 'GET',
          path: lookupPath(org),
          respond: () =>
            hanging.includes(org) ? neverResponds() : ownerOnly({ ...project, org_id: org.id }),
        },
        {
          method: 'GET',
          path: `${lookupPath(org)}/agents/${agent.id}`,
          respond: () =>
            ownerOnly({
              agent: { ...agent, org_id: org.id },
              machine_ids: [],
              mcp_connections: [],
            }),
        },
      ]
    }),
  ])
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', fetch: api.fetch })
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: 30_000 } },
  })
  queryClient.setQueryData(getCurrentUserQueryKey({ client }), me)
  if (cachedList) {
    const path = { orgID: cachedList.org.id }
    const older = { ...project, id: `proj_${'o'.repeat(26)}`, org_id: path.orgID, name: 'Older' }
    queryClient.setQueryData(listVisibleProjectsInfiniteQueryKey({ path, client }), {
      pages: [{ data: [older], next_cursor: cachedList.cursor ?? null }],
      pageParams: [{ path }],
    })
  }

  const rootRoute = createRootRoute({
    component: () => (
      <ActiveOrgProvider>
        <Suspense fallback={null}>
          <Outlet />
        </Suspense>
      </ActiveOrgProvider>
    ),
  })
  const router = createRouter({
    routeTree: rootRoute.addChildren([
      createRoute({
        getParentRoute: () => rootRoute,
        path: '/projects/$projectId',
        component: () => (
          <ProjectPageFrame>{({ project }) => <p>{project?.name} overview</p>}</ProjectPageFrame>
        ),
      }),
      createRoute({
        getParentRoute: () => rootRoute,
        path: '/projects/$projectId/agents/$agentId',
        component: AgentDetail,
      }),
    ]),
    defaultErrorComponent: RootError,
    history: createMemoryHistory({ initialEntries: [path] }),
  })

  await act(async () => {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={queryClient}>
          <Suspense fallback={null}>
            <RouterProvider router={router} />
          </Suspense>
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
  return { api, queryClient, router }
}

async function switchToBeta() {
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('This project is in the Beta organization')
  })
  expect(dom.container.textContent).not.toContain('Gamma')
  await act(async () => {
    button('Switch to Beta').click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
}

it.each([
  { page: 'project not found', path: overviewPath, loaded: 'Launch overview' },
  { page: '404 error', path: agentPath, loaded: agent.name },
])(
  'offers the organization that has the project from the $page screen',
  async ({ path, loaded }) => {
    const { router } = await renderAt(path, { orgs: [acme, ...otherOrgs, beta] })

    await switchToBeta()

    await waitForUI(() => {
      expect(dom.container.textContent).toContain(loaded)
    })
    expect(router.state.location.pathname).toBe(path)
    expect(window.localStorage.getItem('omnara-active-org')).toBe(beta.id)
  },
)

it('limits concurrent lookups and stops starting new ones after a match', async () => {
  hanging = otherOrgs
  const { api } = await renderAt(overviewPath, { orgs: [acme, beta, ...otherOrgs] })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Switch to Beta')
  })
  expect(api.requests.filter(({ url }) => url.pathname.endsWith(project.id))).toHaveLength(4)
})

it.each([
  { page: 'project not found', path: overviewPath, text: 'Project not found' },
  { page: '404 error', path: agentPath, text: 'Something went wrong' },
])('skips repeat lookups on focus and reconnect for $page', async ({ path, text }) => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  const { api } = await renderAt(path, { owner: null })
  await waitForUI(() => {
    expect(dom.container.textContent).toContain(text)
  })
  expect(dom.container.textContent).not.toContain('Switch to')

  vi.setSystemTime(Date.now() + 31_000)
  act(() => {
    focusManager.setFocused(false)
    focusManager.setFocused(true)
  })
  await waitForUI(() => {
    expect(api.requestsTo('GET', `/api/v1/orgs/${acme.id}/projects`)).toHaveLength(2)
  })

  vi.setSystemTime(Date.now() + 31_000)
  act(() => {
    onlineManager.setOnline(false)
    onlineManager.setOnline(true)
  })
  await waitForUI(() => {
    expect(api.requestsTo('GET', `/api/v1/orgs/${acme.id}/projects`)).toHaveLength(3)
  })
  expect(api.requestsTo('GET', lookupPath(gamma))).toHaveLength(1)
  expect(dom.container.textContent).toContain(text)
})

it('shows an incomplete lookup while offline and resumes when back online', async () => {
  onlineManager.setOnline(false)
  const { api } = await renderAt(overviewPath, { cachedList: { org: acme } })
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Could not load project')
  })
  expect(dom.container.textContent).toContain('Reload')
  expect(api.requestsTo('GET', lookupPath(beta))).toHaveLength(0)

  act(() => {
    onlineManager.setOnline(true)
  })
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Switch to Beta')
  })
})

it.each([null, 'old'])(
  'shows loading while refreshing the first page after switching (cursor: %s)',
  async (cursor) => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    const { api } = await renderAt(overviewPath, {
      cachedList: { org: beta, cursor, delayMs: 1_000 },
    })

    await switchToBeta()

    expect(dom.container.textContent).toContain('Loading')
    expect(dom.container.textContent).not.toContain('Project not found')
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1_000)
    })
    await waitForUI(() => {
      expect(dom.container.textContent).toContain('Launch overview')
    })
    const requests = api.requestsTo('GET', `/api/v1/orgs/${beta.id}/projects`)
    expect(requests.map(({ url }) => url.searchParams.get('cursor'))).toEqual([null])
  },
)

it('does not look up other organizations when the current one has the project', async () => {
  const { api } = await renderAt(`/projects/${project.id}/agents/agt_deleted`, {
    owner: acme,
  })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Something went wrong')
  })
  expect(api.requestsTo('GET', lookupPath(beta))).toHaveLength(0)
  expect(api.requestsTo('GET', lookupPath(gamma))).toHaveLength(0)
})

it('stops automatic pagination when the next page fails', async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  const { api } = await renderAt(overviewPath, {
    cachedList: { org: acme, cursor: 'next', delayMs: 100, errorStatus: 403 },
  })
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Could not load project')
  })
  await act(async () => {
    await vi.advanceTimersByTimeAsync(1_000)
  })
  expect(dom.container.textContent).toContain('Reload')
  expect(api.requestsTo('GET', `/api/v1/orgs/${acme.id}/projects`)).toHaveLength(1)
  expect(api.requestsTo('GET', lookupPath(beta))).toHaveLength(0)
})

it.each([
  { path: agentPath, message: 'Something went wrong' },
  { path: overviewPath, message: 'Still loading project' },
])(
  'limits the spinner to five seconds across pagination and lookup on $path',
  async ({ path, message }) => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    hanging = [gamma]
    const { api } = await renderAt(path, {
      owner: null,
      cachedList: { org: acme, cursor: 'next', delayMs: 3_000 },
    })
    await waitForUI(() => {
      expect(dom.container.textContent).toContain('Loading')
    })
    expect(dom.container.textContent).not.toContain('Something went wrong')
    expect(api.requestsTo('GET', lookupPath(gamma))).toHaveLength(0)

    await act(async () => {
      await vi.advanceTimersByTimeAsync(3_000)
    })
    await waitForUI(() => {
      expect(api.requestsTo('GET', lookupPath(gamma))).toHaveLength(1)
    })
    expect(dom.container.textContent).toContain('Loading')
    await act(async () => {
      await vi.advanceTimersByTimeAsync(2_000)
    })

    await waitForUI(() => {
      expect(dom.container.textContent).toContain('Reload')
    })
    expect(dom.container.textContent).toContain(message)
    expect(dom.container.textContent).not.toContain('Project not found')
    expect(dom.container.textContent).not.toContain('Switch to')
  },
)

it.each([true, false])('keeps the latest result after a timeout (revoked: %s)', async (revoked) => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  const { api, queryClient } = await renderAt(overviewPath)
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Switch to Beta')
  })

  if (revoked) {
    gone = [beta]
    await act(async () => {
      await queryClient.invalidateQueries()
    })
    await waitForUI(() => {
      expect(dom.container.textContent).toContain('Project not found')
    })
  }

  hanging = [beta]
  await act(async () => {
    const refetch = queryClient.invalidateQueries()
    await vi.advanceTimersByTimeAsync(5_000)
    await refetch
    await vi.advanceTimersByTimeAsync(1)
  })
  expect(api.requestsTo('GET', lookupPath(beta))).toHaveLength(revoked ? 3 : 2)
  if (!revoked) expect(api.requestsTo('GET', lookupPath(gamma))).toHaveLength(1)
  expect(dom.container.textContent).toContain(revoked ? 'Project not found' : 'Switch to Beta')
})
