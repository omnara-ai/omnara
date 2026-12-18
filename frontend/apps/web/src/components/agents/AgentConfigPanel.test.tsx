/** @vitest-environment happy-dom */

import { type Agent, type AgentConfig, schemas, type ToolCatalog } from '@omnara/sdk'
import {
  createControlledPromise,
  createMemoryHistory,
  createRootRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router'
import {
  act,
  type ComponentProps,
  createContext,
  createRef,
  type ReactNode,
  useContext,
} from 'react'
import { beforeAll, expect, it, vi } from 'vitest'
import { parse } from 'yaml'
import * as z from 'zod'

import { AgentCompiledConfig } from '@/components/agents/AgentCompiledConfig'
import { AgentConfigPanel } from '@/components/agents/AgentConfigPanel'
import { savePendingMcpBuilderOAuth } from '@/components/agents/pendingMcpBuilderOAuth'
import { createBasicConfigSession } from '@/components/agents/useAgentBuilderForm'
import { ActiveOrgContext } from '@/lib/active-org-context'
import {
  savePendingMcpSecretGrants,
  takePendingMcpSecretGrants,
} from '@/lib/pending-mcp-secret-grants'
import { fakeApi, jsonResponse } from '@/test/fake-api'
import { agentConfigModel, currentUserOrg, fakeId, projectModelGrant } from '@/test/fixtures'
import { renderIntegration } from '@/test/integration-render'
import { setupTestRoot } from '@/test/react-act'
import { button, enter, waitForUI } from '@/test/secret-editor'

const dom = setupTestRoot()

it('keeps the saved compiled view separate from an unsaved form', async () => {
  const { root, container } = dom
  const onSubmit = vi.fn((event: React.SyntheticEvent) => {
    event.preventDefault()
  })
  const definition: AgentConfig['compiled_definition'] = {
    instruction: 'Saved instruction.',
    model: { configured_model_id: fakeId('mdl') },
    tools: {
      storage_read: { enabled: true, permission: { mode: 'always_allow', parameters: {} } },
    },
  }
  act(() => {
    root.render(
      <form onSubmit={onSubmit}>
        <textarea aria-label="Draft" defaultValue="Unsaved instruction." />
        <AgentCompiledConfig definition={definition} />
      </form>,
    )
  })
  expect(container.querySelector('pre')).toBeNull()
  const draft = container.querySelector('textarea')
  const trigger = container.querySelector<HTMLButtonElement>('[data-slot="collapsible-trigger"]')
  expect(trigger?.textContent).toBe('Compiled config (saved)')
  expect(trigger?.getAttribute('aria-expanded')).toBe('false')
  act(() => {
    trigger?.click()
  })
  await vi.waitFor(() => {
    expect(JSON.parse(container.querySelector('pre')?.textContent ?? '')).toEqual(definition)
  })
  expect(container.querySelector('textarea')).toBe(draft)
  expect(draft?.value).toBe('Unsaved instruction.')
  expect(onSubmit).not.toHaveBeenCalled()
  act(() => {
    trigger?.click()
  })
  expect(trigger?.getAttribute('aria-expanded')).toBe('false')
  expect(draft?.value).toBe('Unsaved instruction.')
  expect(onSubmit).not.toHaveBeenCalled()
})

it.each([false, true])(
  'opens the editor from the generated source of a launched agent (subagent: %s)',
  async (subagent) => {
    const config = { ...saved, source: undefined }
    const dirty = createRef<boolean>()
    const panel = (current: AgentConfig) =>
      panelFor(
        current,
        { managed: false, canManage: false, onClose: vi.fn(), dirtyRef: dirty },
        {
          parent_agent_id: subagent ? fakeId('agt') : undefined,
        },
      )
    const configPath = `${projectPath}/agent-configs/${config.id}`
    const nextPath = `${projectPath}/agent-configs/${upgraded.id}`
    const unavailable = () => jsonResponse({ code: 'unavailable', message: 'Try again.' }, 503)
    const api = fakeApi([
      { method: 'GET', path: configPath, respond: () => Response.json(config) },
      {
        method: 'GET',
        path: `${configPath}/generated-source`,
        respond: () =>
          api.requestsTo('GET', `${configPath}/generated-source`).length === 1
            ? unavailable()
            : Response.json({ source: saved.source }),
      },
      {
        method: 'GET',
        path: nextPath,
        respond: () =>
          api.requestsTo('GET', nextPath).length === 1 ? unavailable() : Response.json(upgraded),
      },
      {
        method: 'GET',
        path: '/api/v1/tool-catalog',
        respond: () => Response.json(catalog),
      },
      ...[`/api/v1/orgs/${orgId}/projects`, `${projectPath}/integrations`].map((path) => ({
        method: 'GET' as const,
        path,
        respond: () => jsonResponse({ data: [], next_cursor: null }),
      })),
    ])
    const { rerender } = renderIntegration(dom.root, api, panel(config))
    async function retryRead(expectedInstruction: string) {
      await waitForUI(() => {
        expect(dom.container.textContent).toContain('Couldn’t load the agent config.')
        expect(instructions()).toBeNull()
        expect(button('Close')).toBeDefined()
      })
      click('Retry')
      await waitForUI(() => {
        expect(instructions()).toMatchObject({ readOnly: true, value: expectedInstruction })
      })
      expect(button('Close')).toBeDefined()
      expect(dirty.current).toBe(false)
    }
    await retryRead(saved.compiled_definition.instruction)
    rerender(panel(upgraded))
    await retryRead(upgraded.compiled_definition.instruction)
  },
)

const PanelContext = createContext<ReactNode>(null)
function Panel() {
  return useContext(PanelContext)
}
const router = createRouter({
  routeTree: createRootRoute({ component: Panel }),
  history: createMemoryHistory(),
})
beforeAll(async () => {
  await router.load()
})
const org = currentUserOrg()
const orgId = org.id
const projectId = fakeId('proj')
const projectPath = `/api/v1/orgs/${orgId}/projects/${projectId}`
const allow = { mode: 'always_allow', parameters: {} }
const modes = [
  { name: 'always_allow', label: 'Always allow', description: '', parameters_schema: {} },
]
const permissions = { default_permission: allow, permission_modes: modes }
const catalog: ToolCatalog = {
  built_in_tools: [
    { name: 'web_fetch', description: '', ...permissions },
    { name: 'storage_read', description: '', implicit: true, ...permissions },
    { name: 'tool_search', description: '', implicit: true, ...permissions },
  ],
  custom_tool_permissions: permissions,
  mcp_tool_permissions: permissions,
}
const toolModel = projectModelGrant()
const alternate = projectModelGrant({ id: `mdl_${'e'.repeat(26)}`, name: 'alternate-model' })
const noTools = projectModelGrant({
  id: `mdl_${'f'.repeat(26)}`,
  name: 'no-tools',
  supports_tools: false,
})
const agentID = fakeId('agt')
const updatePath = `${projectPath}/agents/${agentID}/config`

function assistantConfig(key: string, name: string, instruction: string): AgentConfig {
  const id = `acfg_${key.repeat(26)}`
  const modelId = `mdl_${key.repeat(26)}`
  return {
    id,
    org_id: orgId,
    project_id: projectId,
    created_at: '2026-09-16T00:00:00Z',
    effective_definition_hash: id,
    source: `instruction: ${instruction}
model:
  provider_config: openrouter
  name: ${name}
tools:
  dashboard_click:
    type: custom
    description: Click a visible dashboard control.
    code_mode: false
    timeout_seconds: 5
    input_schema:
      type: object
      properties:
        target: {type: string}
      required: [target]
      additionalProperties: false
  web_fetch:
    permission: {mode: always_allow}
  tool_search:
    enabled: false
`,
    source_format: 'yaml',
    model: agentConfigModel({
      configured_model_id: modelId,
      provider_config: 'openrouter',
      name,
    }),
    compiled_definition: {
      instruction,
      model: { configured_model_id: modelId },
      tools: {
        dashboard_click: {
          enabled: true,
          type: 'custom',
          permission: allow,
          description: 'Click a visible dashboard control.',
        },
        storage_read: { enabled: true, type: 'built_in', permission: allow },
        tool_search: { enabled: false, type: 'built_in', permission: allow },
        web_fetch: { enabled: true, type: 'built_in', permission: allow },
      },
    },
  }
}
const saved = assistantConfig('c', 'saved-model', 'Help with Omnara.')
const upgraded = assistantConfig('d', 'upgraded-model', 'Help with Omnara 2.')

function panelFor(
  config: AgentConfig,
  props: Pick<
    ComponentProps<typeof AgentConfigPanel>,
    'managed' | 'canManage' | 'onClose' | 'dirtyRef'
  >,
  agent: Partial<Pick<Agent, 'parent_agent_id'>> = {},
) {
  return (
    <ActiveOrgContext.Provider
      value={{ orgs: [org], activeOrg: org, setActiveOrgId: () => undefined }}
    >
      <PanelContext
        value={
          <AgentConfigPanel
            orgId={orgId}
            projectId={projectId}
            agent={{
              id: agentID,
              org_id: orgId,
              project_id: projectId,
              name: 'Omnara assistant',
              state: 'active',
              ...agent,
              current_config_id: config.id,
              created_at: config.created_at,
              updated_at: config.created_at,
            }}
            {...props}
          />
        }
      >
        <RouterProvider router={router} />
      </PanelContext>
    </ActiveOrgContext.Provider>
  )
}

function saveResponse() {
  return Response.json({
    agent_config: upgraded,
    agent_input: {
      id: fakeId('ain'),
      agent_id: agentID,
      input_kind: 'config_change',
      state: 'received',
      delivery_mode: 'immediate',
      queued_at: upgraded.created_at,
    },
    event_id: fakeId('evt'),
  })
}

async function renderAssistant(canManage: boolean) {
  const api = fakeApi([
    {
      method: 'GET',
      path: `${projectPath}/agent-configs/${saved.id}`,
      respond: () => Response.json(saved),
    },
    {
      method: 'GET',
      path: '/api/v1/tool-catalog',
      respond: () => Response.json(catalog),
    },
    {
      method: 'POST',
      path: `${projectPath}/agent-configs/tools`,
      respond: () =>
        jsonResponse({
          tools: ['storage_read', 'tool_search'].map((name) => ({
            name,
            type: 'built_in',
            enabled: name !== 'tool_search',
            permission: allow,
          })),
        }),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects`,
      respond: () => jsonResponse({ data: [], next_cursor: null }),
    },
    {
      method: 'GET',
      path: `${projectPath}/model-grants`,
      respond: () => jsonResponse({ data: [toolModel, alternate, noTools], next_cursor: null }),
    },
    { method: 'POST', path: updatePath, respond: saveResponse },
  ])
  const onClose = vi.fn()
  const dirty = createRef<boolean>()
  const { rerender } = renderIntegration(
    dom.root,
    api,
    panelFor(saved, { managed: true, canManage, onClose, dirtyRef: dirty }),
  )
  await waitForUI(() => {
    expect(instructions()).toMatchObject({ readOnly: true, value: 'Help with Omnara.' })
  })
  return { api, rerender, onClose, dirty }
}

function click(name: string) {
  act(() => {
    button(name).click()
  })
}

const model = () => dom.container.querySelector<HTMLButtonElement>('#agent-config-model')
const instructions = () =>
  dom.container.querySelector<HTMLTextAreaElement>('#agent-config-basic-instruction')
async function selectModel(name: string) {
  act(() => {
    model()?.click()
  })
  let choice: HTMLElement | undefined
  await waitForUI(() => {
    const options = [...document.querySelectorAll<HTMLElement>('[role="option"]')]
    choice = options.find((option) => option.textContent.startsWith(name))
    expect(choice).toBeDefined()
    expect(options.some((option) => option.textContent.startsWith(noTools.model.name))).toBe(false)
  })
  act(() => {
    choice?.click()
  })
  await waitForUI(() => {
    expect(model()?.textContent).toContain(name)
  })
}

it('edits a managed assistant in the normal editor, except its instructions and tools', async () => {
  const { api, onClose, dirty } = await renderAssistant(true)
  expect(button('Add tools').disabled).toBe(true)
  await waitForUI(() => {
    expect(button('Remove web_fetch').disabled).toBe(true)
  })
  expect(button('Remove dashboard_click').disabled).toBe(true)
  await selectModel(alternate.model.name)
  expect(dirty.current).toBe(true)
  click('Save config')
  await waitForUI(() => {
    expect(onClose).toHaveBeenCalledOnce()
  })
  const body = schemas.zUpdateAgentConfigRequest.parse(api.requestsTo('POST', updatePath)[0]?.body)
  expect(body).toMatchObject({ source_format: 'yaml', expected_current_config_id: saved.id })
  expect(parse(z.string().parse(body.source))).toEqual({
    ...parse(saved.source ?? ''),
    model: { provider_config: 'openrouter', name: alternate.model.name },
  })
})

it('preserves a reopened ordinary editor when the previous save finishes', async () => {
  const pending = createControlledPromise<Response>()
  const withSelectedModel = assistantConfig('a', toolModel.model.name, 'Help with Omnara 3.')
  const api = fakeApi([
    {
      method: 'GET',
      path: `${projectPath}/agent-configs/${withSelectedModel.id}`,
      respond: () => Response.json(withSelectedModel),
    },
    {
      method: 'GET',
      path: `/api/v1/orgs/${orgId}/projects`,
      respond: () => jsonResponse({ data: [], next_cursor: null }),
    },
    {
      method: 'GET',
      path: `${projectPath}/model-grants`,
      respond: () => Response.json({ data: [toolModel], next_cursor: null }),
    },
    {
      method: 'POST',
      path: updatePath,
      respond: () =>
        api.requestsTo('POST', updatePath).length === 1
          ? pending
          : jsonResponse(
              { code: 'state_transition_conflict', error: 'state transition conflict' },
              409,
            ),
    },
  ])
  const onClose = vi.fn()
  const panel = panelFor(withSelectedModel, {
    managed: false,
    canManage: true,
    dirtyRef: createRef(),
    onClose,
  })
  const { cache, rerender } = renderIntegration(dom.root, api, panel)
  await waitForUI(() => {
    expect(instructions()?.readOnly).toBe(false)
  })
  await enter('Instructions *', 'First draft.')
  click('Save config')
  await waitForUI(() => {
    expect(api.requestsTo('POST', updatePath)).toHaveLength(1)
    expect(instructions()?.closest('[inert]')).toBeTruthy()
  })
  rerender(null)
  rerender(panel)
  await enter('Instructions *', 'New draft.')
  pending.resolve(saveResponse())
  await waitForUI(() => {
    expect(cache.getMutationCache().getAll()[0]?.state.status).toBe('success')
  })
  expect(onClose).not.toHaveBeenCalled()
  click('Save config')
  await waitForUI(() => {
    expect(dom.container.textContent).toContain(
      'The agent’s configuration changed while you were editing.',
    )
  })
  expect(onClose).not.toHaveBeenCalled()
  expect(instructions()?.closest('[inert]')).toBeNull()
  expect(instructions()?.value).toBe('New draft.')
})

it('leaves a pending MCP sign-in for an editable Builder', async () => {
  const previous = window.location.href
  const draft = createBasicConfigSession(saved.source ?? '', 'yaml').initialDraft
  if (!draft) throw new Error('Expected an editable assistant fixture')
  savePendingMcpBuilderOAuth({
    returnPath: window.location.pathname,
    serverId: 'docs',
    agentName: null,
    draft: { ...draft, modelName: alternate.model.name },
  })
  savePendingMcpSecretGrants(orgId, [projectId])
  window.history.replaceState(null, '', '?mcp_oauth=success&secret_id=sec_a')
  try {
    const { api, rerender, dirty, onClose } = await renderAssistant(false)
    expect(model()?.disabled).toBe(true)
    expect(api.requests.filter((request) => request.method !== 'GET')).toEqual([])
    expect(takePendingMcpSecretGrants(orgId)).toEqual([projectId])
    rerender(panelFor(saved, { managed: true, canManage: true, onClose, dirtyRef: dirty }))
    await waitForUI(() => {
      expect(model()?.textContent).toContain(alternate.model.name)
      expect(dirty.current).toBe(true)
    })
  } finally {
    window.history.replaceState(null, '', previous)
    window.sessionStorage.clear()
  }
})
