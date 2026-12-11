/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import { createOmnaraClient } from '@omnara/sdk'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import { act, Suspense } from 'react'
import { expect, it } from 'vitest'

import { ActiveOrgContext } from '@/lib/active-org-context'
import { SecretsPage } from '@/routes/SecretsPage'
import { fakeApi, jsonResponse } from '@/test/fake-api'
import { fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'
import { waitForUI } from '@/test/secret-editor'

const orgId = fakeId('org')
const timestamp = '2026-08-03T00:00:00Z'

function makeProject(id: string, name: string) {
  return {
    id,
    org_id: orgId,
    name,
    access: { can_read: true, can_manage: true, can_manage_access: true, can_operate: true },
    created_at: timestamp,
    updated_at: timestamp,
  }
}

const alpha = makeProject(`proj_${'a'.repeat(26)}`, 'Alpha')
const beta = makeProject(`proj_${'b'.repeat(26)}`, 'Beta')

const dom = setupTestRoot()

async function renderSecretsPage(initialEntry: string, projects = [alpha, beta]) {
  const api = fakeApi([
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/secrets`,
      respond: () => jsonResponse({ data: [], next_cursor: null }),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects`,
      respond: () => jsonResponse({ data: projects, next_cursor: null }),
    },
  ])
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', fetch: api.fetch })
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const rootRoute = createRootRoute()
  const router = createRouter({
    routeTree: rootRoute.addChildren([
      createRoute({
        getParentRoute: () => rootRoute,
        path: '/secrets',
        component: () => (
          <ActiveOrgContext
            value={{
              orgs: [],
              activeOrg: { id: orgId, name: 'Acme', role: 'owner', created_at: timestamp },
              setActiveOrgId: () => undefined,
            }}
          >
            <SecretsPage />
          </ActiveOrgContext>
        ),
      }),
      createRoute({
        getParentRoute: () => rootRoute,
        path: '/projects/$projectId/secrets',
        component: () => <div>Project secrets route</div>,
      }),
    ]),
    history: createMemoryHistory({ initialEntries: [initialEntry] }),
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

  return { router, queryClient }
}

it('shows a Project tab on the org view with a prompt to select a project', async () => {
  const { router, queryClient } = await renderSecretsPage('/secrets')

  await waitForUI(() => {
    const tabs = [...dom.container.querySelectorAll<HTMLElement>('[role="tab"]')].map((tab) =>
      tab.textContent.trim(),
    )
    expect(tabs).toEqual(['User', 'Organization', 'Project'])
    expect(dom.container.textContent).toContain('No secrets yet.')
  })

  const projectTab = [...dom.container.querySelectorAll<HTMLElement>('[role="tab"]')].find(
    (tab) => tab.textContent.trim() === 'Project',
  )
  if (!projectTab) throw new Error('Missing Project tab')

  await act(async () => {
    projectTab.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, button: 0 }))
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(router.state.location.href).toBe('/secrets?owner=project')
    expect(dom.container.textContent).toContain('Select a project to see its secrets')
  })

  await waitForUI(() => {
    const picker = [...dom.container.querySelectorAll<HTMLButtonElement>('button')].find(
      (btn) => btn.textContent.trim() === 'Select project',
    )
    expect(picker).toBeDefined()
  })

  const picker = [...dom.container.querySelectorAll<HTMLButtonElement>('button')].find(
    (btn) => btn.textContent.trim() === 'Select project',
  )
  if (!picker) throw new Error('Missing Select project button')

  await act(async () => {
    picker.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, button: 0 }))
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
  await act(async () => {
    const betaOption = [...document.querySelectorAll<HTMLElement>('[role="menuitem"]')].find(
      (item) => item.textContent.trim() === 'Beta',
    )
    if (!betaOption) throw new Error('Missing Beta project menu item')
    betaOption.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(router.state.location.pathname).toBe(`/projects/${beta.id}/secrets`)
  })
  queryClient.clear()
})

it('opens directly on the Project tab when owner=project is in the URL', async () => {
  const { queryClient } = await renderSecretsPage('/secrets?owner=project', [])

  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Select a project to see its secrets')
    const projectTab = [...dom.container.querySelectorAll<HTMLElement>('[role="tab"]')].find(
      (tab) => tab.textContent.trim() === 'Project',
    )
    expect(projectTab?.getAttribute('data-state')).toBe('active')
  })
  queryClient.clear()
})
