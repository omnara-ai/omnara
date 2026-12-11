/** @vitest-environment happy-dom */

import { OmnaraClientProvider, useOmnaraClient } from '@omnara/react'
import { createOmnaraClient } from '@omnara/sdk'
import {
  getCurrentUserQueryKey,
  getIntegrationOptions,
  getProjectQueryKey,
  listVisibleProjectsInfiniteQueryKey,
} from '@omnara/sdk/tanstack'
import {
  focusManager,
  QueryClient,
  QueryClientProvider,
  useSuspenseQuery,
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
import { z } from 'zod'

import { ActiveOrgProvider } from '@/components/active-org/ActiveOrgProvider'
import { ProjectPageFrame } from '@/components/projects/ProjectPageFrame'
import { useActiveOrg } from '@/lib/use-active-org'
import { RootError } from '@/routes/RootError'
import { fakeApi, jsonResponse, type JsonValue, neverResponds } from '@/test/fake-api'
import { currentUser, currentUserOrg, integration } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'
import { button, waitForUI } from '@/test/secret-editor'

const acme = currentUserOrg({ id: `org_${'a'.repeat(26)}`, name: 'Acme' })
const beta = currentUserOrg({ id: `org_${'b'.repeat(26)}`, name: 'Beta' })
const gamma = currentUserOrg({ id: `org_${'c'.repeat(26)}`, name: 'Gamma' })
const timestamp = '2026-01-01T00:00:00Z'
const project = {
  id: `proj_${'p'.repeat(26)}`,
  org_id: beta.id,
  name: 'Launch',
  access: { can_read: true, can_manage: true, can_manage_access: true, can_operate: true },
  created_at: timestamp,
  updated_at: timestamp,
}
const alerts = integration({ project_id: project.id, name: 'launch-alerts' })
const overviewPath = `/projects/${project.id}`
const integrationPath = `/projects/${project.id}/integrations/${alerts.id}`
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
})

function IntegrationDetail() {
  const { activeOrg } = useActiveOrg()
  const client = useOmnaraClient()
  const { projectId = '', integrationId = '' } = useParams({ strict: false })
  const { data } = useSuspenseQuery(
    getIntegrationOptions({
      path: { orgID: activeOrg.id, projectID: projectId, integrationID: integrationId },
      client,
    }),
  )
  return <p>{data.name}</p>
}

async function renderAt(
  path: string,
  {
    owner = beta,
    cachedBetaList = false,
  }: { owner?: { id: string } | null; cachedBetaList?: boolean } = {},
) {
  window.localStorage.setItem('omnara-active-org', acme.id)
  const api = fakeApi(
    [acme, beta, gamma].flatMap((org) => {
      const owns = org.id === owner?.id
      const ownerOnly = (body: JsonValue) =>
        owns && !gone.includes(org)
          ? jsonResponse(body)
          : jsonResponse({ code: 'not_found', error: 'not found' }, 404)
      return [
        {
          method: 'GET',
          path: `/api/v1/orgs/${org.id}/projects`,
          respond: () =>
            jsonResponse({ data: owns ? [{ ...project, org_id: org.id }] : [], next_cursor: null }),
        },
        {
          method: 'GET',
          path: lookupPath(org),
          respond: () =>
            hanging.includes(org) ? neverResponds() : ownerOnly({ ...project, org_id: org.id }),
        },
        {
          method: 'GET',
          path: `${lookupPath(org)}/integrations/${alerts.id}`,
          respond: () => ownerOnly(z.json().parse(alerts)),
        },
      ]
    }),
  )
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1' })
  client.setConfig({ fetch: api.fetch })
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: 30_000 } },
  })
  queryClient.setQueryData(getCurrentUserQueryKey({ client }), currentUser([acme, beta, gamma]))
  if (cachedBetaList) {
    queryClient.setQueryData(
      listVisibleProjectsInfiniteQueryKey({ path: { orgID: beta.id }, client }),
      {
        pages: [{ data: [], next_cursor: null }],
        pageParams: [{ path: { orgID: beta.id } }],
      },
    )
  }

  const rootRoute = createRootRoute()
  const layoutRoute = createRoute({
    getParentRoute: () => rootRoute,
    id: 'layout',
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
      layoutRoute.addChildren([
        createRoute({
          getParentRoute: () => layoutRoute,
          path: '/projects/$projectId',
          component: () => (
            <ProjectPageFrame>{({ project }) => <p>{project?.name} overview</p>}</ProjectPageFrame>
          ),
        }),
        createRoute({
          getParentRoute: () => layoutRoute,
          path: '/projects/$projectId/integrations/$integrationId',
          component: IntegrationDetail,
        }),
      ]),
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
  return { api, client, queryClient, router }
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
  { page: '404 error', path: integrationPath, loaded: 'launch-alerts' },
])(
  'offers the organization that has the project from the $page screen',
  async ({ path, loaded }) => {
    const { router } = await renderAt(path)

    await switchToBeta()

    await waitForUI(() => {
      expect(dom.container.textContent).toContain(loaded)
    })
    expect(router.state.location.pathname).toBe(path)
    expect(window.localStorage.getItem('omnara-active-org')).toBe(beta.id)
  },
)

it.each([
  { page: 'project not found', path: overviewPath, text: 'Project not found' },
  { page: '404 error', path: integrationPath, text: 'Something went wrong' },
])('keeps the $page screen when no other organization has the project', async ({ path, text }) => {
  await renderAt(path, { owner: null })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain(text)
  })
  expect(dom.container.textContent).not.toContain('Switch to')
})

it('offers the match before other organizations finish loading', async () => {
  hanging = [gamma]
  await renderAt(overviewPath)

  await waitForUI(() => {
    expect(dom.container.textContent).toContain('This project is in the Beta organization')
  })
})

it('keeps the screen while lookups refetch on window focus', async () => {
  const { api } = await renderAt(overviewPath, { owner: null })
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Project not found')
  })

  hanging = [gamma]
  act(() => {
    focusManager.setFocused(false)
    focusManager.setFocused(true)
  })
  await waitForUI(() => {
    expect(api.requestsTo('GET', lookupPath(gamma))).toHaveLength(2)
  })
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 20))
  })

  expect(dom.container.textContent).toContain('Project not found')
})

it('loads the project after switching when a cached list is missing it', async () => {
  await renderAt(overviewPath, { cachedBetaList: true })

  await switchToBeta()

  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Launch overview')
  })
})

it('does not look up other organizations when the current one has the project', async () => {
  const { api } = await renderAt(`/projects/${project.id}/integrations/itg_deleted`, {
    owner: acme,
  })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Something went wrong')
  })
  expect(api.requestsTo('GET', lookupPath(beta))).toHaveLength(0)
  expect(api.requestsTo('GET', lookupPath(gamma))).toHaveLength(0)
})

it('drops the match when a refetch finds the project gone', async () => {
  const { queryClient } = await renderAt(overviewPath)
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('This project is in the Beta organization')
  })

  gone = [beta]
  await act(async () => {
    await queryClient.invalidateQueries()
  })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Project not found')
  })
})

it('shows the 404 error once a lookup times out', async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  hanging = [gamma]
  await renderAt(integrationPath, { owner: null })
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Loading')
  })

  await act(async () => {
    await vi.advanceTimersByTimeAsync(5_000)
  })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Something went wrong')
  })
})

it('keeps the match when its refetch times out', async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true })
  const { client, queryClient } = await renderAt(overviewPath)
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('This project is in the Beta organization')
  })

  hanging = [beta]
  await act(async () => {
    void queryClient.invalidateQueries()
    await vi.advanceTimersByTimeAsync(5_000)
  })
  const betaLookup = getProjectQueryKey({ path: { orgID: beta.id, projectID: project.id }, client })
  await waitForUI(() => {
    expect(queryClient.getQueryState(betaLookup)?.status).toBe('error')
  })
  await act(async () => {
    await vi.advanceTimersByTimeAsync(50)
  })

  expect(dom.container.textContent).toContain('This project is in the Beta organization')
})
