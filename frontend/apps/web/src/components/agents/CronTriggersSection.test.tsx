/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import { createOmnaraClient, type CronTrigger } from '@omnara/sdk'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import {
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterContextProvider,
} from '@tanstack/react-router'
import { act } from 'react'
import { expect, it, vi } from 'vitest'

import { CronTriggersList } from '@/components/agents/CronTriggersSection'
import { ActiveOrgContext } from '@/lib/active-org-context'
import { type FakeApi, fakeApi, jsonResponse } from '@/test/fake-api'
import { currentUserOrg, fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'
import { translateTextNodes } from '@/test/translate-text-nodes'

const orgId = fakeId('org')
const projectId = fakeId('proj')
const timestamp = '2026-01-01T00:00:00Z'
const triggersPath = `/api/v1/orgs/${orgId}/projects/${projectId}/cron-triggers`

const dom = setupTestRoot()

it('pauses a schedule after a browser translator rewrites its next run', async () => {
  let trigger: CronTrigger & { target: { type: 'profile'; agent_profile_id: string } } = {
    id: fakeId('cron'),
    org_id: orgId,
    project_id: projectId,
    name: 'nightly-report',
    target: { type: 'profile', agent_profile_id: fakeId('aprf') },
    cron: '0 0 1 1 *',
    timezone: 'UTC',
    message_template: 'Write the report.',
    enabled: true,
    last_fired_at: null,
    next_fire_at: '2026-12-31T00:00:00Z',
    failure_report: null,
    last_run: null,
    created_at: timestamp,
    updated_at: timestamp,
  }
  const api = fakeApi([
    {
      method: 'GET',
      path: triggersPath,
      respond: () => jsonResponse({ data: [trigger], next_cursor: null }),
    },
    {
      method: 'PATCH',
      path: `${triggersPath}/${trigger.id}`,
      respond: () => {
        trigger = { ...trigger, enabled: false, next_fire_at: null }
        return jsonResponse(trigger)
      },
    },
  ])
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1' })
  client.setConfig({ fetch: api.fetch })
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })

  act(() => {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={queryClient}>
          <CronTriggersList
            orgId={orgId}
            projectId={projectId}
            canManage
            filters={{}}
            emptyMessage="No schedules"
          />
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
  })
  await vi.waitFor(() => {
    expect(dom.container.textContent).toContain('next')
  })
  translateTextNodes(dom.container)

  act(() => {
    dom.container
      .querySelector<HTMLButtonElement>('[aria-label="Disable schedule nightly-report"]')
      ?.click()
  })
  await vi.waitFor(() => {
    expect(
      dom.container.querySelector('[aria-label="Enable schedule nightly-report"]'),
    ).not.toBeNull()
  })
  expect(dom.container.textContent).not.toContain('next')
})

const creditsTrigger: CronTrigger = {
  id: fakeId('cron'),
  org_id: orgId,
  project_id: projectId,
  name: 'credits-report',
  target: { type: 'profile', agent_profile_id: fakeId('aprf') },
  cron: '0 9 * * *',
  timezone: 'UTC',
  message_template: 'Write the report.',
  enabled: true,
  last_fired_at: null,
  next_fire_at: '2026-12-31T09:00:00Z',
  failure_report: {
    message: 'Insufficient Omnara credits.',
    will_retry: false,
    failed_at: timestamp,
    code: 'managed_work_admission_denied',
  },
  last_run: null,
  created_at: timestamp,
  updated_at: timestamp,
}

async function renderFailureRows(billingURL?: string, role = 'admin') {
  const failing: CronTrigger = {
    ...creditsTrigger,
    id: fakeId('cron'),
    name: 'broken-report',
    failure_report: {
      message: 'render cron trigger message: bad template',
      will_retry: false,
      failed_at: timestamp,
    },
  }
  const api = fakeApi([
    {
      method: 'GET',
      path: triggersPath,
      respond: () =>
        Response.json({
          data: [
            creditsTrigger,
            failing,
            { ...creditsTrigger, id: fakeId('cron'), name: 'paused-report', enabled: false },
          ],
          next_cursor: null,
        }),
    },
  ])
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1' })
  client.setConfig({ fetch: api.fetch })
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  queryClient.setQueryDefaults(['web-config'], { enabled: false })
  queryClient.setQueryData(['web-config'], {
    apiURL: 'https://omnara.test/api/v1',
    publicURL: 'https://omnara.test',
    billingURL,
  })
  const activeOrg = currentUserOrg({ id: orgId, role })

  act(() => {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={queryClient}>
          <ActiveOrgContext.Provider
            value={{ orgs: [activeOrg], activeOrg, setActiveOrgId: () => undefined }}
          >
            <CronTriggersList
              orgId={orgId}
              projectId={projectId}
              canManage
              filters={{}}
              emptyMessage="No schedules"
            />
          </ActiveOrgContext.Provider>
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
  })
  await vi.waitFor(() => {
    expect(dom.container.textContent).toContain('credits-report')
  })
  return [...dom.container.querySelectorAll('li')]
}

it('shows skipped credit runs with a billing link and keeps other failures', async () => {
  const [skipped, broken, paused] = await renderFailureRows('https://billing.test')
  expect(skipped?.textContent).toContain('Out of credits')
  expect(skipped?.textContent).toContain('· Add credits · runs resume automatically')
  expect(skipped?.textContent).not.toContain('Insufficient Omnara credits')
  expect(skipped?.textContent).not.toContain('Failing')
  expect(skipped?.textContent).not.toContain('will not retry')
  expect(skipped?.querySelector('a')?.getAttribute('href')).toBe(
    `https://billing.test?org=${orgId}`,
  )
  expect(broken?.textContent).toContain('Failing')
  expect(broken?.textContent).toContain(
    'render cron trigger message: bad template · will not retry',
  )
  expect(broken?.textContent).not.toContain('Out of credits')
  expect(paused?.textContent).toContain('· Add credits')
  expect(paused?.textContent).not.toContain('runs resume automatically')
})

it('asks members to have an admin add credits', async () => {
  const [skipped] = await renderFailureRows('https://billing.test', 'member')
  expect(skipped?.textContent).toContain('Out of credits')
  expect(skipped?.textContent).toContain(
    '· Ask an organization admin to add credits · runs resume automatically',
  )
  expect(skipped?.querySelector('a')).toBeNull()
})

it('shows skipped credit runs as ordinary failures without billing', async () => {
  const [skipped] = await renderFailureRows()
  expect(skipped?.textContent).toContain('Failing')
  expect(skipped?.textContent).toContain('Insufficient Omnara credits. · will not retry')
  expect(skipped?.textContent).not.toContain('Out of credits')
  expect(skipped?.querySelector('a')).toBeNull()
})

function renderRunList(
  api: FakeApi,
  props: { runDisabled?: boolean; beforeRun?: () => boolean } = {},
) {
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', maxRetries: 0 })
  client.setConfig({ fetch: api.fetch })
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  queryClient.setQueryDefaults(['web-config'], { enabled: false })
  queryClient.setQueryData(['web-config'], {
    apiURL: 'https://omnara.test/api/v1',
    publicURL: 'https://omnara.test',
    billingURL: 'https://billing.test',
  })
  const activeOrg = currentUserOrg({ id: orgId, role: 'admin' })
  const router = createRouter({ routeTree: createRootRoute(), history: createMemoryHistory() })
  act(() => {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={queryClient}>
          <RouterContextProvider router={router}>
            <ActiveOrgContext.Provider
              value={{ orgs: [activeOrg], activeOrg, setActiveOrgId: () => undefined }}
            >
              <CronTriggersList
                orgId={orgId}
                projectId={projectId}
                canManage
                filters={{}}
                emptyMessage="No schedules"
                {...props}
              />
            </ActiveOrgContext.Provider>
          </RouterContextProvider>
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
  })
  return { router, queryClient }
}

async function clickRun(name: string) {
  await vi.waitFor(() => {
    expect(dom.container.querySelector(`[aria-label="Run schedule ${name} now"]`)).not.toBeNull()
  })
  act(() => {
    dom.container
      .querySelector<HTMLButtonElement>(`[aria-label="Run schedule ${name} now"]`)
      ?.click()
  })
}

it('runs a profile schedule now and opens the launched agent', async () => {
  const agentId = fakeId('agt')
  const trigger: CronTrigger = { ...creditsTrigger, enabled: false, failure_report: null }
  const runPath = `${triggersPath}/${trigger.id}/run`
  const api = fakeApi([
    {
      method: 'GET',
      path: triggersPath,
      respond: () => Response.json({ data: [trigger], next_cursor: null }),
    },
    { method: 'POST', path: runPath, respond: () => jsonResponse({ agent_id: agentId }) },
  ])
  const { router } = renderRunList(api)

  await clickRun(trigger.name)

  await vi.waitFor(() => {
    expect(router.state.location.pathname).toBe(`/projects/${projectId}/agents/${agentId}/events`)
  })
  expect(api.requestsTo('POST', runPath)).toHaveLength(1)
})

it('refreshes the agent backlog after running an agent schedule', async () => {
  const agentId = fakeId('agt')
  const trigger: CronTrigger = {
    ...creditsTrigger,
    failure_report: null,
    target: { type: 'agent', agent_id: agentId, delivery_mode: 'queued' },
  }
  const api = fakeApi([
    {
      method: 'GET',
      path: triggersPath,
      respond: () => Response.json({ data: [trigger], next_cursor: null }),
    },
    {
      method: 'POST',
      path: `${triggersPath}/${trigger.id}/run`,
      respond: () => jsonResponse({ agent_id: agentId }),
    },
  ])
  const { queryClient } = renderRunList(api)
  const invalidate = vi.spyOn(queryClient, 'invalidateQueries')

  await clickRun(trigger.name)

  await vi.waitFor(() => {
    expect(invalidate).toHaveBeenCalledWith({
      queryKey: [
        expect.objectContaining({
          _id: 'listQueuedBacklogInputs',
          path: { orgID: orgId, projectID: projectId, agentID: agentId },
        }),
      ],
    })
  })
})

it('shows run credit errors inline and alerts other run errors', async () => {
  const trigger: CronTrigger = { ...creditsTrigger, failure_report: null }
  const runPath = `${triggersPath}/${trigger.id}/run`
  const errors = [
    { error: 'Insufficient Omnara credits.', code: 'managed_work_admission_denied' },
    { error: 'integration is unavailable', code: 'conflict' },
  ]
  const api = fakeApi([
    {
      method: 'GET',
      path: triggersPath,
      respond: () => Response.json({ data: [trigger], next_cursor: null }),
    },
    { method: 'POST', path: runPath, respond: () => jsonResponse(errors.shift() ?? {}, 409) },
  ])
  const alert = vi.fn()
  vi.stubGlobal('alert', alert)
  renderRunList(api)

  await clickRun(trigger.name)
  await vi.waitFor(() => {
    expect(dom.container.querySelector('[role="alert"]')?.textContent).toBe(
      'Insufficient Omnara credits. Add credits',
    )
  })
  expect(dom.container.querySelector('[role="alert"] a')?.getAttribute('href')).toBe(
    `https://billing.test?org=${orgId}`,
  )
  expect(alert).not.toHaveBeenCalled()

  await clickRun(trigger.name)
  await vi.waitFor(() => {
    expect(alert).toHaveBeenCalledWith(expect.stringContaining('integration is unavailable'))
  })
  expect(dom.container.querySelector('[role="alert"]')).toBeNull()
  vi.unstubAllGlobals()
})

it('shows the API credits error when billing is not configured', async () => {
  const trigger: CronTrigger = { ...creditsTrigger, failure_report: null }
  const runPath = `${triggersPath}/${trigger.id}/run`
  const api = fakeApi([
    {
      method: 'GET',
      path: triggersPath,
      respond: () => Response.json({ data: [trigger], next_cursor: null }),
    },
    {
      method: 'POST',
      path: runPath,
      respond: () =>
        jsonResponse(
          { error: 'Insufficient Omnara credits.', code: 'managed_work_admission_denied' },
          409,
        ),
    },
  ])
  const { queryClient } = renderRunList(api)
  queryClient.setQueryData(['web-config'], {
    apiURL: 'https://omnara.test/api/v1',
    publicURL: 'https://omnara.test',
  })

  await clickRun(trigger.name)

  await vi.waitFor(() => {
    expect(dom.container.querySelector('[role="alert"]')?.textContent).toBe(
      'Insufficient Omnara credits.',
    )
  })
  expect(dom.container.querySelector('[role="alert"] a')).toBeNull()
})

it('asks before running when the caller has a reason to stop', async () => {
  const trigger: CronTrigger = { ...creditsTrigger, failure_report: null }
  const runPath = `${triggersPath}/${trigger.id}/run`
  const api = fakeApi([
    {
      method: 'GET',
      path: triggersPath,
      respond: () => Response.json({ data: [trigger], next_cursor: null }),
    },
    { method: 'POST', path: runPath, respond: () => jsonResponse({ agent_id: fakeId('agt') }) },
  ])
  const beforeRun = vi.fn(() => false)
  renderRunList(api, { beforeRun })

  await clickRun(trigger.name)

  expect(beforeRun).toHaveBeenCalledTimes(1)
  expect(api.requestsTo('POST', runPath)).toHaveLength(0)
})

it('disables running schedules when the caller says they cannot run', async () => {
  const api = fakeApi([
    {
      method: 'GET',
      path: triggersPath,
      respond: () =>
        Response.json({ data: [{ ...creditsTrigger, failure_report: null }], next_cursor: null }),
    },
  ])
  renderRunList(api, { runDisabled: true })
  await vi.waitFor(() => {
    expect(
      dom.container.querySelector('[aria-label="Run schedule credits-report now"]'),
    ).not.toBeNull()
  })
  expect(
    dom.container.querySelector<HTMLButtonElement>('[aria-label="Run schedule credits-report now"]')
      ?.disabled,
  ).toBe(true)
  expect(
    dom.container.querySelector<HTMLButtonElement>('[aria-label="Edit schedule credits-report"]')
      ?.disabled,
  ).toBe(false)
})
