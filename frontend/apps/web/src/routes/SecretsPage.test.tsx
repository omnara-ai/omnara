/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import { createOmnaraClient, type CurrentUserOrg, type VisibleProject } from '@omnara/sdk'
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

function makeProject(
  id: string,
  name: string,
  access: Partial<VisibleProject['access']> = {},
): VisibleProject {
  return {
    id,
    org_id: orgId,
    name,
    access: {
      can_read: true,
      can_manage: true,
      can_manage_access: true,
      can_operate: true,
      ...access,
    },
    created_at: timestamp,
    updated_at: timestamp,
  }
}

const alpha = makeProject(`proj_${'a'.repeat(26)}`, 'Alpha')
const beta = makeProject(`proj_${'b'.repeat(26)}`, 'Beta')
const viewerOnly = makeProject(`proj_${'c'.repeat(26)}`, 'Viewer Project', {
  can_manage: false,
  can_manage_access: false,
})

const dom = setupTestRoot()

interface RenderOptions {
  role?: CurrentUserOrg['role']
  projects?: VisibleProject[]
  respondProjects?: (request: { url: URL }) => Response
}

async function renderSecretsPage(initialEntry: string, options: RenderOptions = {}) {
  const { role = 'owner', projects = [alpha, beta], respondProjects } = options
  const api = fakeApi([
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/secrets`,
      respond: () => jsonResponse({ data: [], next_cursor: null }),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects`,
      respond: respondProjects ?? (() => jsonResponse({ data: projects, next_cursor: null })),
    },
  ])
  const client = createOmnaraClient({
    baseUrl: 'https://omnara.test/api/v1',
    fetch: api.fetch,
    maxRetries: 0,
  })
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
              activeOrg: { id: orgId, name: 'Acme', role, created_at: timestamp },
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

function findButton(label: string) {
  return [...dom.container.querySelectorAll<HTMLButtonElement>('button')].find(
    (btn) => btn.textContent.trim() === label,
  )
}

function findTab(label: string) {
  return [...dom.container.querySelectorAll<HTMLElement>('[role="tab"]')].find(
    (tab) => tab.textContent.trim() === label,
  )
}

function findMenuItem(label: string) {
  return [...document.querySelectorAll<HTMLElement>('[role="menuitem"]')].find(
    (item) => item.textContent.trim() === label,
  )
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

  const projectTab = findTab('Project')
  if (!projectTab) throw new Error('Missing Project tab')

  await act(async () => {
    projectTab.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, button: 0 }))
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(router.state.location.href).toBe('/secrets?owner=project')
    expect(dom.container.textContent).toContain('Select a project to see its secrets')
    expect(findButton('Select project')).toBeDefined()
  })

  const picker = findButton('Select project')
  if (!picker) throw new Error('Missing Select project button')

  await act(async () => {
    picker.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, button: 0 }))
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
  await act(async () => {
    const betaOption = findMenuItem('Beta')
    if (!betaOption) throw new Error('Missing Beta project menu item')
    betaOption.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(router.state.location.pathname).toBe(`/projects/${beta.id}/secrets`)
  })
  queryClient.clear()
})

it('preserves keyboard focus when arrowing across User, Organization, and Project tabs', async () => {
  const { router, queryClient } = await renderSecretsPage('/secrets')

  await waitForUI(() => {
    expect(findTab('User')).toBeDefined()
  })

  const userTab = findTab('User')
  if (!userTab) throw new Error('Missing User tab')

  await act(async () => {
    userTab.focus()
    userTab.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true }))
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(router.state.location.href).toBe('/secrets?owner=organization')
    expect(document.activeElement).toBe(findTab('Organization'))
  })

  await act(async () => {
    document.activeElement?.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true }),
    )
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(router.state.location.href).toBe('/secrets?owner=project')
    expect(document.activeElement).toBe(findTab('Project'))
  })
  queryClient.clear()
})

it('names the only manageable project when linking directly to its secrets', async () => {
  const { router, queryClient } = await renderSecretsPage('/secrets?owner=project', {
    projects: [alpha],
  })

  await waitForUI(() => {
    const link = [...dom.container.querySelectorAll<HTMLAnchorElement>('a')].find(
      (anchor) => anchor.textContent.trim() === 'Open Alpha',
    )
    expect(link).toBeDefined()
    expect(findButton('Select project')).toBeUndefined()
  })

  const link = [...dom.container.querySelectorAll<HTMLAnchorElement>('a')].find(
    (anchor) => anchor.textContent.trim() === 'Open Alpha',
  )
  if (!link) throw new Error('Missing Open Alpha link')

  await act(async () => {
    link.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(router.state.location.pathname).toBe(`/projects/${alpha.id}/secrets`)
  })
  queryClient.clear()
})

it('opens directly on the Project tab with a create action for org owners when there are no projects', async () => {
  const { queryClient } = await renderSecretsPage('/secrets?owner=project', {
    role: 'owner',
    projects: [],
  })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain(
      'No projects yet. Create a project to manage project secrets.',
    )
    expect(findButton('Create a project')).toBeDefined()
    expect(findTab('Project')?.getAttribute('data-state')).toBe('active')
  })
  queryClient.clear()
})

it('explains missing permissions for an org member with only non-manageable projects', async () => {
  const { queryClient } = await renderSecretsPage('/secrets?owner=project', {
    role: 'member',
    projects: [viewerOnly],
  })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain(
      'You don’t have permission to view secrets in any projects.',
    )
    expect(dom.container.textContent).not.toContain('Select a project to see its secrets')
    expect(findButton('Select project')).toBeUndefined()
    expect(findButton('Create a project')).toBeUndefined()
  })
  queryClient.clear()
})

it('explains when an org member has no visible projects', async () => {
  const { queryClient } = await renderSecretsPage('/secrets?owner=project', {
    role: 'member',
    projects: [],
  })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain('There are no projects whose secrets you can view.')
    expect(findButton('Select project')).toBeUndefined()
    expect(findButton('Create a project')).toBeUndefined()
  })
  queryClient.clear()
})

it('keeps page-1 projects usable when page 2 fails and loads page 2 on retry', async () => {
  let page2Attempts = 0
  const { router, queryClient } = await renderSecretsPage('/secrets?owner=project', {
    respondProjects: ({ url }) => {
      const cursor = url.searchParams.get('cursor')
      if (!cursor) {
        return jsonResponse({ data: [alpha], next_cursor: 'page-2' })
      }
      page2Attempts += 1
      if (page2Attempts === 1) {
        return jsonResponse({ code: 'unavailable', error: 'Try again' }, 503)
      }
      return jsonResponse({ data: [beta], next_cursor: null })
    },
  })

  await waitForUI(() => {
    expect(findButton('Select project')).toBeDefined()
  })

  const picker = findButton('Select project')
  if (!picker) throw new Error('Missing Select project button')

  await act(async () => {
    picker.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, button: 0 }))
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(findMenuItem('Alpha')).toBeDefined()
    expect(findMenuItem('Load more projects')).toBeDefined()
  })

  await act(async () => {
    findMenuItem('Load more projects')?.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(document.body.textContent).toContain('Couldn’t load more projects.')
    expect(findMenuItem('Alpha')).toBeDefined()
    expect(findMenuItem('Retry loading more')).toBeDefined()
  })

  await act(async () => {
    findMenuItem('Retry loading more')?.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(findMenuItem('Alpha')).toBeDefined()
    expect(findMenuItem('Beta')).toBeDefined()
    expect(findMenuItem('Retry loading more')).toBeUndefined()
  })

  await act(async () => {
    findMenuItem('Beta')?.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(router.state.location.pathname).toBe(`/projects/${beta.id}/secrets`)
  })
  queryClient.clear()
})

it('offers Load more and Retry when page 1 has only non-manageable projects', async () => {
  let page2Attempts = 0
  const { queryClient } = await renderSecretsPage('/secrets?owner=project', {
    role: 'member',
    respondProjects: ({ url }) => {
      const cursor = url.searchParams.get('cursor')
      if (!cursor) {
        return jsonResponse({ data: [viewerOnly], next_cursor: 'page-2' })
      }
      page2Attempts += 1
      if (page2Attempts === 1) {
        return jsonResponse({ code: 'unavailable', error: 'Try again' }, 503)
      }
      return jsonResponse({ data: [beta], next_cursor: null })
    },
  })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain(
      'No projects whose secrets you can view on the loaded pages yet.',
    )
    expect(findButton('Load more projects')).toBeDefined()
  })

  await act(async () => {
    findButton('Load more projects')?.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Couldn’t load more projects.')
    expect(findButton('Retry')).toBeDefined()
  })

  await act(async () => {
    findButton('Retry')?.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    const link = [...dom.container.querySelectorAll<HTMLAnchorElement>('a')].find(
      (anchor) => anchor.textContent.trim() === 'Open Beta',
    )
    expect(link).toBeDefined()
  })
  queryClient.clear()
})

it('shows an error and retries when the initial project fetch fails', async () => {
  let attempts = 0
  const { queryClient } = await renderSecretsPage('/secrets?owner=project', {
    respondProjects: () => {
      attempts += 1
      if (attempts === 1) {
        return jsonResponse({ code: 'unavailable', error: 'Try again' }, 503)
      }
      return jsonResponse({ data: [alpha, beta], next_cursor: null })
    },
  })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Couldn’t load projects.')
    expect(findButton('Retry')).toBeDefined()
  })

  await act(async () => {
    findButton('Retry')?.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Select a project to see its secrets')
    expect(findButton('Select project')).toBeDefined()
  })
  queryClient.clear()
})

it('shows New secret only for manageable owner tabs and opens the create dialog', async () => {
  const { queryClient } = await renderSecretsPage('/secrets', { role: 'member' })

  await waitForUI(() => {
    expect(findButton('New secret')).toBeDefined()
  })

  await act(async () => {
    findButton('New secret')?.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(document.querySelector('[role="dialog"]')).not.toBeNull()
  })

  await act(async () => {
    const cancel = [...document.querySelectorAll<HTMLButtonElement>('button')].find(
      (btn) => btn.textContent.trim() === 'Cancel',
    )
    cancel?.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  const orgTab = findTab('Organization')
  if (!orgTab) throw new Error('Missing Organization tab')

  await act(async () => {
    orgTab.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, button: 0 }))
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(dom.container.textContent).toContain('You don’t have permission to view secrets here.')
    expect(findButton('New secret')).toBeUndefined()
  })

  const projectTab = findTab('Project')
  if (!projectTab) throw new Error('Missing Project tab')

  await act(async () => {
    projectTab.dispatchEvent(new MouseEvent('mousedown', { bubbles: true, button: 0 }))
    await new Promise((resolve) => setTimeout(resolve, 0))
  })

  await waitForUI(() => {
    expect(findButton('New secret')).toBeUndefined()
    expect(findButton('Select project')).toBeDefined()
  })
  queryClient.clear()
})
