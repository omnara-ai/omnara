/** @vitest-environment happy-dom */

import { OmnaraClientProvider, useAgentPanel, useCreateAssistantAgent } from '@omnara/react'
import { type AgentPanel, createOmnaraClient, type VisibleProject } from '@omnara/sdk'
import { getAgentPanelQueryKey } from '@omnara/sdk/tanstack'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act } from 'react'
import { expect, it } from 'vitest'

import { fakeApi, jsonResponse } from '@/test/fake-api'
import { currentUserOrg, fakeId, projectModelGrant } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'
import { waitForUI } from '@/test/secret-editor'

import { AssistantCreateForm } from './AssistantCreateForm'

const timestamp = '2026-01-01T00:00:00Z'
const org = currentUserOrg({ name: 'Acme' })
const project: VisibleProject = {
  id: fakeId('proj'),
  org_id: org.id,
  name: 'Default',
  created_at: timestamp,
  updated_at: timestamp,
  access: { can_read: true, can_manage: true, can_manage_access: true, can_operate: true },
}
const grant = projectModelGrant()
const withoutTools = projectModelGrant({
  id: `mdl_${'b'.repeat(26)}`,
  name: 'plain-model',
  supports_tools: false,
})

const dom = setupTestRoot()

it('creates with the prefilled project and the first model that supports tools, found on a later page', async () => {
  let panel: AgentPanel = { state: 'empty' }
  const connected: AgentPanel = {
    state: 'ready',
    selection: {
      agent_id: fakeId('agt'),
      name: 'Omnara assistant',
      can_operate: true,
      scope: {
        org_id: org.id,
        org_name: org.name,
        project_id: project.id,
        project_name: project.name,
      },
    },
  }
  const createPath = `/api/v1/orgs/${org.id}/assistant-agents`
  const api = fakeApi([
    {
      method: 'GET',
      path: `/api/v1/orgs/${org.id}/me/agent-panel`,
      respond: () => jsonResponse(panel),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${org.id}/projects`,
      respond: () => jsonResponse({ data: [project], next_cursor: null }),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${org.id}/projects/${project.id}/model-grants`,
      respond: ({ url }) =>
        url.searchParams.get('cursor') === 'later'
          ? jsonResponse({ data: [grant], next_cursor: null })
          : jsonResponse({ data: [withoutTools], next_cursor: 'later' }),
    },
    {
      method: 'POST',
      path: createPath,
      respond: () => {
        panel = connected
        return jsonResponse({ agent_id: fakeId('agt'), panel })
      },
    },
  ])
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', maxRetries: 0 })
  client.setConfig({ fetch: api.fetch })
  const cache = new QueryClient({
    defaultOptions: { queries: { retry: false, staleTime: Infinity } },
  })
  cache.setQueryData(getAgentPanelQueryKey({ client, path: { orgID: org.id } }), panel)
  function Setup() {
    const { data } = useAgentPanel(org.id)
    const create = useCreateAssistantAgent(org.id)
    return data?.selection != null ? null : (
      <AssistantCreateForm
        org={org}
        project={project}
        create={create}
        disabled={create.isPending}
      />
    )
  }
  await act(async () => {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={cache}>
          <Setup />
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
  const create = () =>
    [...dom.container.querySelectorAll('button')].find(
      (item) => item.textContent.trim() === 'Create assistant',
    )
  await waitForUI(() => {
    expect(create()?.disabled).toBe(false)
  })
  await act(async () => {
    create()?.click()
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
  await waitForUI(() => {
    expect(create()).toBeUndefined()
    expect(api.requestsTo('GET', `/api/v1/orgs/${org.id}/me/agent-panel`)).toHaveLength(1)
  })
  expect(api.requestsTo('POST', createPath).map(({ body }) => body)).toMatchObject([
    { project_id: project.id, model_id: grant.model.id },
  ])
})
