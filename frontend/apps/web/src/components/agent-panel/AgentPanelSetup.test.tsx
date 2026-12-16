/** @vitest-environment happy-dom */

import { createControlledPromise } from '@tanstack/react-router'
import { act } from 'react'
import { expect, it, vi } from 'vitest'

import { jsonResponse } from '@/test/fake-api'
import { fakeId, projectModelGrant } from '@/test/fixtures'
import { waitForUI } from '@/test/secret-editor'

import { dom, mountPanel } from './agent-panel-test-fixture'

const orgPath = `/api/v1/orgs/${fakeId('org')}`
const assistant = { agent_id: fakeId('agt'), project_id: fakeId('proj') }
const createPath = `${orgPath}/assistant-agents`
const grantsPath = `${orgPath}/projects/${fakeId('proj')}/model-grants`

async function click(element: HTMLButtonElement) {
  await act(async () => {
    element.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
}

it('keeps the selected project and eligible model after closing setup during a lost request', async () => {
  const firstPost = createControlledPromise<Response>()
  const grant = projectModelGrant()
  const plain = projectModelGrant({ id: `mdl_${'b'.repeat(26)}`, supports_tools: false })
  let grants = [grant]
  let attempts = 0
  const { api, cache, button, open } = await mountPanel({
    welcome: 'setup',
    routes: [
      {
        method: 'GET',
        path: grantsPath,
        respond: ({ url }) =>
          url.searchParams.has('cursor')
            ? jsonResponse({ data: grants, next_cursor: null })
            : jsonResponse({ data: [plain], next_cursor: 'next' }),
      },
      {
        method: 'GET',
        path: `${orgPath}/model-provider-configs`,
        respond: () => jsonResponse({ data: [], next_cursor: null }),
      },
      {
        method: 'POST',
        path: createPath,
        respond: () => (++attempts === 1 ? firstPost : jsonResponse(assistant)),
      },
    ],
  })
  await open()
  const create = () => button('Create assistant')
  await waitForUI(() => {
    expect(create().disabled).toBe(false)
  })
  await click(create())
  await click(button('Close assistant'))
  await open()
  await waitForUI(() => {
    expect(create().disabled).toBe(true)
  })
  firstPost.resolve(jsonResponse({ code: 'service_unavailable', error: 'Response lost' }, 503))
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Response lost')
  })

  const other = projectModelGrant({ id: `mdl_${'c'.repeat(26)}`, name: 'Another model' })
  grants = []
  await act(() => cache.refetchQueries({ type: 'active' }))
  await waitForUI(() => {
    expect(button('Add a model').disabled).toBe(false)
  })
  await click(button('Add a model'))
  await waitForUI(() => {
    expect(button('Cancel')).toBeDefined()
  })
  await click(button('Cancel'))
  grants = [other]
  await act(() => cache.refetchQueries({ type: 'active' }))
  await waitForUI(() => {
    expect(document.getElementById('panel-model')?.textContent).toContain('Choose model')
  })
  grants = [other, grant]
  await act(() => cache.refetchQueries({ type: 'active' }))
  await waitForUI(() => {
    expect(create().disabled).toBe(false)
  })
  await click(create())
  const creates = () => api.requestsTo('POST', createPath)
  await waitForUI(() => {
    expect(creates()).toHaveLength(2)
  })
  const [original, retry] = creates()
  expect(original?.body).toEqual({ project_id: fakeId('proj'), model_id: grant.model.id })
  expect(retry?.body).toEqual(original?.body)
})

async function openOverviewSetup(
  respond: () => Response | Promise<Response> = () => jsonResponse(assistant),
) {
  const panel = await mountPanel({
    overview: true,
    welcome: 'setup',
    history: 'initial',
    routes: [{ method: 'POST', path: createPath, respond }],
  })
  await click(panel.button('Set up assistant'))
  await waitForUI(() => {
    expect(panel.button('Create assistant').disabled).toBe(false)
  })
  return panel
}

it.each(['immediate', 'delayed'])(
  'opens chat over the dashboard with %s membership confirmation',
  async (timing) => {
    const { button, setHasAssistant, delay } = await openOverviewSetup()
    const confirmation = timing === 'delayed' ? createControlledPromise<undefined>() : null
    if (confirmation) delay.membership = confirmation
    setHasAssistant(true)
    await click(button('Create assistant'))
    if (confirmation) {
      await waitForUI(() => {
        expect(dom.container.textContent).toContain('Finishing setup…')
      })
      confirmation.resolve(undefined)
    }
    await waitForUI(() => {
      expect(
        dom.container.querySelector<HTMLTextAreaElement>('dialog[open] textarea')?.disabled,
      ).toBe(false)
      expect(dom.container.querySelector('section h2')?.textContent).toBe('Usage')
    })
  },
)

it('refreshes the account when Skip identifies a different user during creation confirmation', async () => {
  const panel = await openOverviewSetup()
  const confirmation = createControlledPromise<undefined>()
  panel.delay.membership = confirmation
  await click(panel.button('Create assistant'))
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Finishing setup…')
  })
  panel.signInElsewhere()
  await click(panel.button('Skip to dashboard'))
  await waitForUI(() => {
    expect(panel.api.requestsTo('GET', '/api/v1/me')).toHaveLength(1)
  })
  confirmation.resolve(undefined)
})

it('does not open chat for an assignment that arrives after an unconfirmed creation', async () => {
  const { button, setHasAssistant, refreshPanel, api, membershipPath } = await openOverviewSetup()
  await click(button('Create assistant'))
  await waitForUI(() => {
    expect(api.requestsTo('GET', membershipPath)).toHaveLength(1)
    expect(button('Create assistant').disabled).toBe(false)
  })
  setHasAssistant(true)
  await refreshPanel(200)
  await waitForUI(() => {
    expect(button('Open chat')).toBeDefined()
  })
  expect(dom.container.querySelector('dialog')?.open).toBe(false)
})

it('keeps setup private after a denial even if creation finishes late', async () => {
  const create = createControlledPromise<Response>()
  const { button, refreshPanel, delay, api, membershipPath } = await openOverviewSetup(() => create)
  await click(button('Create assistant'))
  await refreshPanel(403)
  await waitForUI(() => {
    expect(document.getElementById('panel-project')).toBeNull()
  })
  delay.membership = createControlledPromise<undefined>()
  create.resolve(jsonResponse(assistant))
  await waitForUI(() => {
    expect(api.requestsTo('GET', membershipPath)).toHaveLength(2)
    expect(dom.container.textContent).toContain('Finishing setup…')
  })
  expect(document.getElementById('panel-project')).toBeNull()
})

it('shows a newly provisioned assistant without reloading or opening chat', async () => {
  vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
  try {
    const { setHasAssistant, button } = await mountPanel({
      overview: true,
      welcome: 'provisioning',
    })
    expect(button('Set up assistant')).toBeDefined()
    setHasAssistant(true)
    await act(() => vi.advanceTimersByTimeAsync(5000))
    await waitForUI(() => {
      expect(button('Open chat')).toBeDefined()
    })
    expect(dom.container.querySelector('dialog')?.open).toBe(false)
  } finally {
    vi.useRealTimers()
  }
})
