/** @vitest-environment happy-dom */

import { OmnaraClientProvider, useAgentPanel, useCreateAssistantAgent } from '@omnara/react'
import {
  type AgentPanel,
  createOmnaraClient,
  type ProjectModelGrantListItem,
  type VisibleProject,
} from '@omnara/sdk'
import { getAgentPanelQueryKey } from '@omnara/sdk/tanstack'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act } from 'react'
import { expect, it, vi } from 'vitest'

import { fakeApi, jsonResponse } from '@/test/fake-api'
import { agentConfigModel, currentUserOrg, fakeId } from '@/test/fixtures'
import { setupTestRoot } from '@/test/react-act'
import { waitForUI } from '@/test/secret-editor'

import { AssistantCreateForm } from './AssistantCreateForm'
import { AssistantModelForm } from './AssistantModelForm'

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
const grant: ProjectModelGrantListItem = {
  grant: {
    id: fakeId('pmog'),
    org_id: org.id,
    project_id: project.id,
    configured_model_id: fakeId('mdl'),
    supported_reasoning_efforts: [],
    input_modalities: [],
    output_modalities: [],
    created_at: timestamp,
    updated_at: timestamp,
  },
  model: {
    id: fakeId('mdl'),
    org_id: org.id,
    model_provider_config_id: fakeId('mpc'),
    name: 'tool-model',
    provider_config: 'openrouter',
    provider_model_slug: 'tool-model',
    created_at: timestamp,
    updated_at: timestamp,
  },
  effective_reasoning: {
    supports_reasoning: false,
    default_reasoning_effort: '',
    supported_reasoning_efforts: [],
  },
  supports_tools: true,
}

const plainModelID = `mdl_${'b'.repeat(26)}`
const withoutTools: ProjectModelGrantListItem = {
  ...grant,
  grant: { ...grant.grant, id: `pmog_${'b'.repeat(26)}`, configured_model_id: plainModelID },
  model: { ...grant.model, id: plainModelID, name: 'plain-model' },
  supports_tools: false,
}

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
        orgID={org.id}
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

it('changes only the assistant model and keeps the editor open if activation fails', async () => {
  const agentID = fakeId('agt')
  const path = `/api/v1/orgs/${org.id}/projects/${project.id}`
  const editPath = `${path}/agent-configs/edit`
  let fail = true
  const api = fakeApi([
    {
      method: 'GET',
      path: `${path}/model-grants`,
      respond: () => jsonResponse({ data: [grant], next_cursor: null }),
    },
    {
      method: 'POST',
      path: editPath,
      respond: () =>
        jsonResponse({
          data: [
            {
              target: { type: 'agent', agent_id: agentID },
              status: fail ? 'failed' : 'updated',
              ...(fail ? { error: 'Model grant changed' } : {}),
            },
          ],
        }),
    },
  ])
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1' })
  client.setConfig({ fetch: api.fetch })
  const close = vi.fn()
  const cache = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  await act(async () => {
    dom.root.render(
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={cache}>
          <AssistantModelForm
            orgID={org.id}
            projectID={project.id}
            agentID={agentID}
            current={agentConfigModel({ configured_model_id: plainModelID })}
            onClose={close}
          />
        </QueryClientProvider>
      </OmnaraClientProvider>,
    )
  })
  await act(async () => {
    dom.container.querySelector<HTMLButtonElement>('#assistant-model')?.click()
  })
  const item = () =>
    [...document.querySelectorAll<HTMLElement>('[role="option"]')].find((element) =>
      element.textContent.includes(grant.model.name),
    )
  await waitForUI(() => {
    expect(item()).toBeDefined()
  })
  await act(async () => {
    item()?.click()
  })
  const save = () =>
    [...dom.container.querySelectorAll('button')].find(
      (element) => element.textContent === 'Save model',
    )
  await act(async () => {
    save()?.click()
  })
  await waitForUI(() => {
    expect(dom.container.querySelector('[role="alert"]')?.textContent).toBe('Model grant changed')
  })
  expect(close).not.toHaveBeenCalled()
  fail = false
  await act(async () => {
    save()?.click()
  })
  await waitForUI(() => {
    expect(close).toHaveBeenCalledOnce()
  })
  expect(api.requestsTo('POST', editPath).at(-1)?.body).toEqual({
    targets: [{ type: 'agent', agent_id: agentID }],
    edits: [
      { type: 'set', path: '/model/provider_config', value: grant.model.provider_config },
      { type: 'set', path: '/model/name', value: grant.model.name },
    ],
  })
})
