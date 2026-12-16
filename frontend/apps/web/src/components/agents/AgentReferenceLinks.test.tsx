/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import { type Agent, createOmnaraClient } from '@omnara/sdk'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import { act } from 'react'
import { afterEach, beforeEach, expect, it } from 'vitest'

import {
  AgentReferenceLink,
  FetchedAgentReferenceLink,
} from '@/components/agents/AgentReferenceLinks'
import { type AgentViewMode, writeAgentViewMode } from '@/lib/agent-view-mode'
import { fakeApi } from '@/test/fake-api'
import { fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'
import { waitForUI } from '@/test/secret-editor'

const orgId = fakeId('org')
const projectId = fakeId('proj')
const parentId = fakeId('agt')
const childId = `agt_${'b'.repeat(26)}`
const pendingParentId = `agt_${'c'.repeat(26)}`
const timestamp = '2026-01-01T00:00:00Z'

const parentAgent: Agent = {
  id: parentId,
  org_id: orgId,
  project_id: projectId,
  state: 'active',
  name: 'Coordinator',
  created_at: timestamp,
  updated_at: timestamp,
}

const childAgent: Agent = {
  id: childId,
  org_id: orgId,
  project_id: projectId,
  parent_agent_id: parentId,
  subagent_key: 'worker',
  state: 'active',
  name: 'Worker',
  created_at: timestamp,
  updated_at: timestamp,
}

const dom = setupTestRoot()

beforeEach(() => {
  window.localStorage.clear()
})

afterEach(() => {
  window.localStorage.clear()
})

function renderLinks(view?: AgentViewMode) {
  const api = fakeApi([
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${parentId}`,
      respond: () =>
        Response.json({
          agent: parentAgent,
          machine_ids: [],
          mcp_connections: [],
          managed: false,
        }),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${pendingParentId}`,
      respond: () => new Promise<Response>(() => undefined),
    },
  ])
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', fetch: api.fetch })
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const router = createRouter({
    routeTree: createRootRoute({
      component: () => (
        <div>
          <span data-case="subagent">
            <AgentReferenceLink agent={childAgent} name="Worker" view={view} />
          </span>
          <span data-case="parent-loaded">
            <FetchedAgentReferenceLink
              orgId={orgId}
              projectId={projectId}
              agentId={parentId}
              view={view}
            />
          </span>
          <span data-case="parent-pending">
            <FetchedAgentReferenceLink
              orgId={orgId}
              projectId={projectId}
              agentId={pendingParentId}
              view={view}
            />
          </span>
        </div>
      ),
    }),
    history: createMemoryHistory({ initialEntries: ['/'] }),
  })
  act(() => {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={queryClient}>
          <RouterProvider router={router} />
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
  })
}

function hrefFor(testCase: string) {
  return dom.container.querySelector(`[data-case="${testCase}"] a`)?.getAttribute('href')
}

it.each(['events', 'chat', 'traces'] as const)(
  'preserves the %s tab on parent and subagent hierarchy links',
  async (view) => {
    renderLinks(view)

    await waitForUI(() => {
      expect(dom.container.querySelector('[data-case="parent-loaded"]')?.textContent).toContain(
        'Coordinator',
      )
    })

    expect(hrefFor('subagent')).toBe(`/projects/${projectId}/agents/${childId}/${view}`)
    expect(hrefFor('parent-loaded')).toBe(`/projects/${projectId}/agents/${parentId}/${view}`)
    expect(hrefFor('parent-pending')).toBe(
      `/projects/${projectId}/agents/${pendingParentId}/${view}`,
    )
  },
)

it('links to the canonical bare agent route when no explicit view is passed', async () => {
  writeAgentViewMode('traces')
  renderLinks()

  await waitForUI(() => {
    expect(dom.container.querySelector('[data-case="parent-loaded"]')?.textContent).toContain(
      'Coordinator',
    )
  })

  expect(hrefFor('subagent')).toBe(`/projects/${projectId}/agents/${childId}`)
  expect(hrefFor('parent-loaded')).toBe(`/projects/${projectId}/agents/${parentId}`)
  expect(hrefFor('parent-pending')).toBe(`/projects/${projectId}/agents/${pendingParentId}`)
})
