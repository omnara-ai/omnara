/** @vitest-environment happy-dom */

import { type Agent, type AgentConfig, type ToolCatalog } from '@omnara/sdk'
import { getToolCatalogQueryKey } from '@omnara/sdk/tanstack'
import {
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
import { createRoot } from 'react-dom/client'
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
import {
  agentConfigModel,
  currentUserOrg,
  fakeId,
  integration,
  projectModelGrant,
} from '@/test/fixtures'
import { renderIntegration } from '@/test/integration-render'
import { enableReactActEnvironment, setupTestRoot } from '@/test/react-act'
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
    const restore = enableReactActEnvironment()
    const container = document.createElement('div')
    document.body.append(container)
    const root = createRoot(container)
    const orgId = fakeId('org')
    const projectId = fakeId('proj')
    const configId = fakeId('acfg')
    const dirty = createRef<boolean>()
    const agent: Agent = {
      id: fakeId('agt'),
      org_id: orgId,
      project_id: projectId,
      name: 'Launched',
      state: 'active',
      parent_agent_id: subagent ? fakeId('agt') : undefined,
      current_config_id: configId,
      created_at: '2026-09-16T00:00:00Z',
      updated_at: '2026-09-16T00:00:00Z',
    }
    const config: AgentConfig = {
      id: configId,
      org_id: orgId,
      project_id: projectId,
      created_at: '2026-09-16T00:00:00Z',
      effective_definition_hash: 'hash',
      model: agentConfigModel(),
      compiled_definition: {
        instruction: 'Help with tickets.',
        model: { configured_model_id: fakeId('mdl') },
      },
    }
    const configPath = `/api/v1/orgs/${orgId}/projects/${projectId}/agent-configs/${configId}`
    const api = fakeApi([
      { method: 'GET', path: configPath, respond: () => Response.json(config) },
      {
        method: 'GET',
        path: `${configPath}/generated-source`,
        respond: () =>
          api.requestsTo('GET', `${configPath}/generated-source`).length === 1
            ? jsonResponse({ code: 'unavailable', message: 'Try again.' }, 503)
            : Response.json({
                source:
                  'instruction: Help with tickets.\nmodel:\n  provider_config: openai-prod\n  name: gpt-test\n',
              }),
      },
    ])
    try {
      const { cache } = renderIntegration(
        root,
        api,
        <AgentConfigPanel
          orgId={orgId}
          projectId={projectId}
          agent={agent}
          managed={false}
          canManage={false}
          onClose={vi.fn()}
          dirtyRef={dirty}
        />,
      )
      await vi.waitFor(() => {
        expect(container.textContent).toContain('Couldn’t load the agent config.')
      })
      act(() => {
        ;[...container.querySelectorAll('button')]
          .find((button) => button.textContent === 'Retry')
          ?.click()
      })
      await vi.waitFor(() => {
        expect(container.querySelector('form')).not.toBeNull()
      })
      expect(api.requestsTo('GET', `${configPath}/generated-source`)).toHaveLength(2)
      expect(container.querySelector('#agent-config-model')).toBeNull()
      expect(button('Cancel editing')).toBeDefined()
      expect(dirty.current).toBe(false)
      cache.clear()
    } finally {
      act(() => {
        root.unmount()
      })
      container.remove()
      restore()
    }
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
  state: Agent['state'] = 'active',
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
              state,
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

async function renderAssistant(
  canManage: boolean,
  state: Agent['state'] = 'active',
  toolCatalog: ToolCatalog | null = catalog,
  initialConfig = saved,
) {
  const server = { update: jsonResponse({}) }
  const api = fakeApi([
    {
      method: 'GET',
      path: `${projectPath}/agent-configs/${initialConfig.id}`,
      respond: () => Response.json(initialConfig),
    },
    {
      method: 'GET',
      path: '/api/v1/tool-catalog',
      respond: () =>
        toolCatalog
          ? Response.json(toolCatalog)
          : jsonResponse({ code: 'unavailable', message: 'Try again.' }, 503),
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
      path: `${projectPath}/integrations`,
      respond: () =>
        Response.json({
          data: [integration({ integration_kind: 'github_pr' })],
          next_cursor: null,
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
    { method: 'POST', path: updatePath, respond: () => server.update.clone() },
  ])
  const onClose = vi.fn()
  const dirty = createRef<boolean>()
  const { cache, client, rerender } = renderIntegration(
    dom.root,
    api,
    panelFor(initialConfig, { managed: true, canManage, onClose, dirtyRef: dirty }, state),
  )
  await waitForUI(() => {
    expect(instructions()).toMatchObject({ readOnly: true, value: 'Help with Omnara.' })
    expect(cache.getQueryState(getToolCatalogQueryKey({ client }))?.status).toBe(
      toolCatalog ? 'success' : 'error',
    )
    if (toolCatalog) expect(button('Built-in tools').getAttribute('aria-expanded')).toBe('false')
  })
  return { api, cache, client, rerender, server, onClose, dirty }
}

function click(name: string) {
  act(() => {
    button(name).click()
  })
}

const model = () => dom.container.querySelector<HTMLButtonElement>('#agent-config-model')
const instructions = () =>
  dom.container.querySelector<HTMLTextAreaElement>('#agent-config-basic-instruction')
const toolRows = () =>
  [...dom.container.querySelectorAll('[role="radiogroup"]')].map(
    (row) =>
      `${row.getAttribute('aria-label')?.replace(' permission', '') ?? ''}: ${row.querySelector('[aria-checked="true"]')?.getAttribute('aria-label') ?? ''}`,
  )
const unlocked = () =>
  [
    ...dom.container.querySelectorAll<HTMLButtonElement | HTMLTextAreaElement>(
      'button, textarea, input:not([aria-hidden])',
    ),
  ]
    .filter(
      (control) =>
        !control.disabled &&
        !('readOnly' in control && control.readOnly) &&
        control.closest('fieldset[disabled]') === null,
    )
    .map((control) => control.getAttribute('aria-label') ?? control.textContent)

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
  const { api, server, onClose, dirty } = await renderAssistant(true)
  expect(button('Add tools').disabled).toBe(true)
  expect(button('Remove web_fetch').disabled).toBe(true)
  expect(button('Remove dashboard_click').disabled).toBe(true)
  expect(button('About dashboard_click')).toBeDefined()
  click('Built-in tools')
  await waitForUI(() => {
    expect(toolRows()).toEqual([
      'web_fetch: Always allow',
      'dashboard_click: Always allow',
      'storage_read: Always allow',
      'tool_search: Disabled',
    ])
  })
  expect(
    [...dom.container.querySelectorAll<HTMLButtonElement>('[role="radio"]')].every(
      (radio) => radio.disabled,
    ),
  ).toBe(true)
  expect(unlocked()).toEqual(
    expect.arrayContaining(['Builder', 'YAML', 'Advanced', 'Cancel editing', 'Save config']),
  )
  click('Advanced')
  await waitForUI(() => {
    expect(
      dom.container.querySelector('#agent-config-git-credentials')?.closest('fieldset')?.disabled,
    ).toBe(false)
  })
  expect(dom.container.textContent).toContain(
    'Omnara manages this assistant’s instructions and tools.',
  )

  await selectModel(alternate.model.name)
  expect(dirty.current).toBe(true)
  server.update = jsonResponse(
    { code: 'conflict', error: 'conflict: the instruction and tools are managed by Omnara' },
    409,
  )
  click('Save config')
  await waitForUI(() => {
    expect(dom.container.textContent).toContain(
      'conflict: the instruction and tools are managed by Omnara',
    )
  })
  expect(dom.container.textContent).not.toContain('changed while you were editing')
  expect(onClose).not.toHaveBeenCalled()

  server.update = Response.json({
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
  click('Save config')
  await waitForUI(() => {
    expect(onClose).toHaveBeenCalledOnce()
  })
  const writes = api.requests.filter(
    (request) => request.method !== 'GET' && !request.url.pathname.endsWith('/agent-configs/tools'),
  )
  expect(writes.map(({ url }) => url.pathname)).toEqual([updatePath, updatePath])
  const body = z
    .object({
      source: z.string(),
      source_format: z.string(),
      expected_current_config_id: z.string(),
    })
    .parse(writes[1]?.body)
  expect(body).toMatchObject({ source_format: 'yaml', expected_current_config_id: saved.id })
  expect(parse(body.source)).toEqual({
    ...parse(saved.source ?? ''),
    model: { provider_config: 'openrouter', name: alternate.model.name },
  })
})

it('preserves a reopened ordinary editor when the previous save finishes', async () => {
  const withSelectedModel = assistantConfig('a', toolModel.model.name, 'Help with Omnara 3.')
  let resolve!: (response: Response) => void
  const pending = new Promise<Response>((finish) => {
    resolve = finish
  })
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
  })
  rerender(null)
  rerender(panel)
  await enter('Instructions *', 'New draft.')
  resolve(
    Response.json({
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
    }),
  )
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
  expect(instructions()?.value).toBe('New draft.')
})

it.each([
  { canManage: false, state: 'active' },
  { canManage: true, state: 'archived' },
] as const)(
  'shows a managed assistant without editing (manager: $canManage, $state)',
  async ({ canManage, state }) => {
    const { api, onClose } = await renderAssistant(canManage, state)
    click('Advanced')
    await waitForUI(() => {
      expect(button('Advanced').getAttribute('aria-expanded')).toBe('true')
      expect(
        dom.container.querySelector('#agent-config-git-credentials')?.closest('fieldset')?.disabled,
      ).toBe(true)
    })
    expect(model()).toMatchObject({ disabled: true, textContent: 'saved-model · openrouter' })
    expect(unlocked()).toEqual([
      'Builder',
      'YAML',
      'About web_fetch',
      'About dashboard_click',
      'Built-in tools',
      'Advanced',
      'Close',
    ])
    click('Advanced')
    expect(button('Advanced').getAttribute('aria-expanded')).toBe('false')
    expect(button('Remove dashboard_click').disabled).toBe(true)
    click('Built-in tools')
    await waitForUI(() => {
      expect(toolRows()).toEqual([
        'web_fetch: Always allow',
        'dashboard_click: Always allow',
        'storage_read: Always allow',
        'tool_search: Disabled',
      ])
    })
    click('Built-in tools')
    await waitForUI(() => {
      expect(toolRows()).toHaveLength(2)
    })
    click('YAML')
    expect(dom.container.textContent).toContain('Config (YAML)')
    expect(button('Compiled config (saved)')).toBeDefined()
    click('Close')
    expect(onClose).toHaveBeenCalledOnce()
    expect(api.requests.map(({ method, url }) => `${method} ${url.pathname}`).sort()).toEqual([
      `GET /api/v1/orgs/${orgId}/projects`,
      `GET ${projectPath}/agent-configs/${saved.id}`,
      `GET ${projectPath}/integrations`,
      'GET /api/v1/tool-catalog',
    ])
  },
)

it.each([
  { condition: 'unavailable', toolCatalog: null },
  {
    condition: 'missing the saved custom permission mode',
    toolCatalog: {
      ...catalog,
      custom_tool_permissions: {
        ...permissions,
        permission_modes: [
          { name: 'always_ask', label: 'Always ask', description: '', parameters_schema: {} },
        ],
      },
    },
  },
])('shows the compiled tools when the catalog is $condition', async ({ toolCatalog }) => {
  const { api } = await renderAssistant(false, 'active', toolCatalog, {
    ...saved,
    source: saved.source?.replace('  dashboard_click:', '  source_only_custom:'),
  })
  if (toolCatalog) {
    expect(button('Always ask')).toBeDefined()
    click('Built-in tools')
  }
  await waitForUI(() => {
    expect(toolRows().sort()).toEqual([
      'dashboard_click: Always allow',
      'storage_read: Always allow',
      'tool_search: Disabled',
      'web_fetch: Always allow',
    ])
  })
  expect(unlocked().filter((name) => !name.startsWith('About '))).toEqual([
    'Builder',
    'YAML',
    ...(toolCatalog ? ['Built-in tools'] : []),
    'Advanced',
    'Close',
  ])
  expect(api.requestsTo('GET', '/api/v1/tool-catalog')).toHaveLength(1)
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
    expect(document.body.textContent).not.toContain('MCP secret connected')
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
