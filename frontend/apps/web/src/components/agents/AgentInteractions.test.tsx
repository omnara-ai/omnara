/** @vitest-environment happy-dom */

import { OmnaraClientProvider, useAgentInteractions } from '@omnara/react'
import { type AgentInteraction, createOmnaraClient } from '@omnara/sdk'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act } from 'react'
import { expect, it, vi } from 'vitest'

import { ActionRefused, capturePage } from '@/components/dashboard-actions/page-view'
import { fakeApi, jsonResponse } from '@/test/fake-api'
import { fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'
import { button, enter, field, waitForUI } from '@/test/secret-editor'

import { AgentInteractions } from './AgentInteractions'

const orgId = fakeId('org')
const projectId = fakeId('proj')
const agentId = fakeId('agt')
const scope = { orgID: orgId, projectID: projectId, agentID: agentId }

function Requests() {
  const query = useAgentInteractions(orgId, projectId, agentId)
  return <AgentInteractions scope={scope} query={query} canOperate />
}

const interaction = {
  id: fakeId('int'),
  org_id: orgId,
  project_id: projectId,
  agent_id: agentId,
  agent_name: 'Worker',
  subagent_key: 'worker',
  tool_call_id: fakeId('tcl'),
  tool_name: 'bash',
  interaction_kind: 'permission',
  state: 'open',
  request: {
    title: 'Allow bash?',
    questions: [
      {
        prompt: 'Allow this tool call?',
        options: [
          { label: 'Allow', allows_text: false },
          { label: 'Deny', allows_text: true },
        ],
      },
    ],
  },
  created_at: '2026-01-01T00:00:00Z',
} satisfies AgentInteraction
const agentPath = `/api/v1/orgs/${orgId}/projects/${projectId}/agents/${agentId}`
const resolvePath = `${agentPath}/interactions/${interaction.id}/resolve`

const dom = setupTestRoot()

async function render(record: AgentInteraction = interaction) {
  const api = fakeApi([
    {
      method: 'GET',
      path: `${agentPath}/interactions`,
      respond: () => Response.json({ data: [record], next_cursor: null }),
    },
    {
      method: 'POST',
      path: resolvePath,
      respond: () => jsonResponse({ ...interaction, state: 'resolved' }),
    },
  ])
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', fetch: api.fetch })
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  await act(async () => {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={queryClient}>
          <Requests />
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
    await Promise.resolve()
  })
  await waitForUI(() => {
    expect(dom.container.querySelector('button')).not.toBeNull()
  })
  return api
}

it.each([
  { ownerID: agentId, label: null },
  { ownerID: `agt_${'b'.repeat(26)}`, label: 'From subagent Worker' },
])('labels interactions by owning agent $ownerID, not its name', async ({ ownerID, label }) => {
  await render({ ...interaction, agent_id: ownerID })
  if (label == null) expect(dom.container.textContent).not.toContain('From subagent')
  else expect(dom.container.textContent).toContain(label)
})

async function pressEnter(label: string, keyCode: number) {
  const event = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })
  Object.defineProperty(event, 'keyCode', { value: keyCode })
  await act(async () => {
    field(label).dispatchEvent(event)
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
}

it('allows a permission request in one click', async () => {
  const api = await render()
  expect(dom.container.textContent).not.toContain('Submit')
  await act(async () => {
    button('Allow').click()
    await Promise.resolve()
  })
  await waitForUI(() => {
    expect(api.requestsTo('POST', resolvePath).map((request) => request.body)).toEqual([
      { answers: [{ option_indices: [0] }] },
    ])
  })
})

it('withdraws a point at Submit when the selected answer changes', async ({ onTestFinished }) => {
  const api = await render({
    ...interaction,
    interaction_kind: 'question',
    request: {
      title: 'Choose a region',
      questions: [{ prompt: 'Which region?', options: [{ label: 'East' }, { label: 'West' }] }],
    },
  })
  const layout = vi
    .spyOn(Element.prototype, 'getBoundingClientRect')
    .mockReturnValue(new DOMRect(0, 0, 10, 10))
  onTestFinished(() => {
    layout.mockRestore()
  })
  act(() => {
    button('West').click()
  })
  const page = capturePage(() => '/')
  const submit = /^button "Submit".+$/m.exec(page.outline)?.[0] ?? ''
  expect(page.resolve(submit, 'point')).toBe(button('Submit'))
  act(() => {
    button('East').click()
  })
  expect(button('Submit').disabled).toBe(false)
  expect(() => page.resolve(submit, 'point')).toThrow(ActionRefused)
  expect(button('East').getAttribute('aria-pressed')).toBe('true')
  expect(api.requestsTo('POST', resolvePath)).toHaveLength(0)
  act(() => {
    button('Submit').click()
  })
  await waitForUI(() => {
    expect(api.requestsTo('POST', resolvePath).map((request) => request.body)).toEqual([
      { answers: [{ option_indices: [0] }] },
    ])
  })
})

it('denies with an optional reason', async () => {
  const api = await render()
  await act(async () => {
    button('Add a reason').click()
    await Promise.resolve()
  })
  await enter('Reason for denying (optional)', '  touches prod  ')
  await act(async () => {
    button('Deny').click()
    await Promise.resolve()
  })
  await waitForUI(() => {
    expect(api.requestsTo('POST', resolvePath).map((request) => request.body)).toEqual([
      { answers: [{ option_indices: [1], text: 'touches prod' }] },
    ])
  })
})

it('denies on Enter, but not on the Enter that confirms an IME candidate', async () => {
  const label = 'Reason for denying (optional)'
  const api = await render()
  await act(async () => {
    button('Add a reason').click()
    await Promise.resolve()
  })
  await enter(label, '本番に触る')
  await pressEnter(label, 229)
  expect(api.requestsTo('POST', resolvePath)).toEqual([])
  await pressEnter(label, 13)
  await waitForUI(() => {
    expect(api.requestsTo('POST', resolvePath).map((request) => request.body)).toEqual([
      { answers: [{ option_indices: [1], text: '本番に触る' }] },
    ])
  })
})
