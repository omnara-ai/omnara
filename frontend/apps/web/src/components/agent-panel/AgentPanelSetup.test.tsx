/** @vitest-environment happy-dom */

import { createControlledPromise } from '@tanstack/react-router'
import { act } from 'react'
import { expect, it, vi } from 'vitest'

import { jsonResponse } from '@/test/fake-api'
import { fakeId, projectModelGrant } from '@/test/fixtures'
import { waitForUI } from '@/test/secret-editor'

import { dom, mountPanel } from './agent-panel-test-fixture'

const orgPath = `/api/v1/orgs/${fakeId('org')}`
const createPath = `${orgPath}/assistant-agents`
const grantsPath = `${orgPath}/projects/${fakeId('proj')}/model-grants`

async function click(element: HTMLButtonElement) {
  await act(async () => {
    element.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
}

it('reuses the original project, eligible model and key after closing setup during a lost request', async () => {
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
        respond: () => (++attempts === 1 ? firstPost : jsonResponse({ agent_id: fakeId('agt') })),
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
  expect(original?.headers.get('Idempotency-Key')).toBeTruthy()
  expect(retry?.headers.get('Idempotency-Key')).toBe(original?.headers.get('Idempotency-Key'))
})

it('opens chat on the dashboard as soon as manual setup succeeds', async () => {
  const create = createControlledPromise<Response>()
  const { button, setConnected } = await mountPanel({
    overview: true,
    welcome: 'setup',
    history: 'initial',
    routes: [
      {
        method: 'POST',
        path: createPath,
        respond: () => create,
      },
    ],
  })
  await click(button('Set up assistant'))
  await waitForUI(() => {
    expect(button('Create assistant').disabled).toBe(false)
  })
  await click(button('Create assistant'))
  await waitForUI(() => {
    expect(button('Create assistant').disabled).toBe(true)
  })
  setConnected(true)
  create.resolve(jsonResponse({ agent_id: fakeId('agt') }))
  await waitForUI(() => {
    expect(
      dom.container.querySelector<HTMLTextAreaElement>('dialog[open] textarea')?.disabled,
    ).toBe(false)
    expect(dom.container.querySelector('section h2')?.textContent).toBe('Usage')
  })
})

it('keeps setup private after a denial even if creation finishes late', async () => {
  const create = createControlledPromise<Response>()
  const { button, refreshPanel, delay, api, membershipPath } = await mountPanel({
    overview: true,
    welcome: 'setup',
    routes: [{ method: 'POST', path: createPath, respond: () => create }],
  })
  await click(button('Set up assistant'))
  await waitForUI(() => {
    expect(button('Create assistant').disabled).toBe(false)
  })
  await click(button('Create assistant'))
  await refreshPanel(403)
  await waitForUI(() => {
    expect(document.getElementById('panel-project')).toBeNull()
  })
  delay.membership = createControlledPromise<undefined>()
  create.resolve(jsonResponse({ agent_id: fakeId('agt') }))
  await waitForUI(() => {
    expect(api.requestsTo('GET', membershipPath)).toHaveLength(2)
    expect(dom.container.textContent).toContain('Finishing setup…')
  })
  expect(document.getElementById('panel-project')).toBeNull()
})

it('shows a newly provisioned assistant without reloading or opening chat', async () => {
  vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
  try {
    const { setConnected, button } = await mountPanel({ overview: true, welcome: 'provisioning' })
    expect(button('Set up assistant')).toBeDefined()
    setConnected(true)
    await act(() => vi.advanceTimersByTimeAsync(5000))
    await waitForUI(() => {
      expect(button('Open chat')).toBeDefined()
    })
    expect(dom.container.querySelector('dialog')?.open).toBe(false)
  } finally {
    vi.useRealTimers()
  }
})
