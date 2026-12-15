/** @vitest-environment happy-dom */

import type { Agent } from '@omnara/sdk'
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import { act } from 'react'
import { createRoot } from 'react-dom/client'
import { expect, it } from 'vitest'

import { fakeApi, neverResponds } from '@/test/fake-api'
import { renderIntegration } from '@/test/integration-render'
import { enableReactActEnvironment } from '@/test/react-act'

import { AgentReferenceLink, FetchedAgentReferenceLink } from './AgentReferenceLinks'

const child: Agent = {
  id: 'child',
  org_id: 'org',
  project_id: 'demo',
  state: 'active',
  name: 'Child',
  created_at: '2026-01-01T00:00:00Z',
  updated_at: '2026-01-01T00:00:00Z',
}

it.each([
  ['events', 'chat'],
  ['chat', 'traces'],
  ['traces', 'events'],
] as const)(
  'updates child and loading parent links from %s to %s without carrying over trace selections',
  async (tab, nextTab) => {
    const rootRoute = createRootRoute()
    const agentRoute = createRoute({
      getParentRoute: () => rootRoute,
      path: '/projects/$projectId/agents/$agentId',
      component: () => (
        <>
          <AgentReferenceLink agent={child} name={child.name} />
          <FetchedAgentReferenceLink orgId="org" projectId="demo" agentId="parent" />
        </>
      ),
    })
    const tabRoutes = [tab, nextTab].map((path) =>
      createRoute({ getParentRoute: () => agentRoute, path }),
    )
    const search = tab === 'traces' ? '?turn=old-turn&span=old-span' : ''
    const router = createRouter({
      routeTree: rootRoute.addChildren([agentRoute.addChildren(tabRoutes)]),
      history: createMemoryHistory({
        initialEntries: [`/projects/demo/agents/current/${tab}${search}`],
      }),
    })
    const api = fakeApi([
      {
        method: 'GET',
        path: '/api/v1/orgs/org/projects/demo/agents/parent',
        respond: neverResponds,
      },
    ])
    const restore = enableReactActEnvironment()
    const container = document.createElement('div')
    const root = createRoot(container)
    const links = () =>
      [...container.querySelectorAll('a')].map((link) => link.getAttribute('href'))
    try {
      await router.load()
      renderIntegration(root, api, <RouterProvider router={router} />)
      expect(links()).toEqual([
        `/projects/demo/agents/child/${tab}`,
        `/projects/demo/agents/parent/${tab}`,
      ])
      await act(() => router.navigate({ to: `/projects/demo/agents/current/${nextTab}` }))
      expect(links()).toEqual([
        `/projects/demo/agents/child/${nextTab}`,
        `/projects/demo/agents/parent/${nextTab}`,
      ])
    } finally {
      act(() => {
        root.unmount()
      })
      restore()
    }
  },
)
