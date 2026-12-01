/** @vitest-environment happy-dom */

import { OmnaraClientProvider } from '@omnara/react'
import { createOmnaraClient, type ToolCatalog, type ToolPermissionProfile } from '@omnara/sdk'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, type ReactNode, useState } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterAll, afterEach, beforeAll, beforeEach, expect, it, vi } from 'vitest'

import { AgentConfigToolsField, type BasicTool } from '@/components/agents/AgentConfigToolsField'
import { toolConfigValid } from '@/components/agents/agentToolConfig'
import { AgentToolConfigField } from '@/components/agents/AgentToolConfigField'
import {
  createBasicConfigSession,
  useAgentBuilderForm,
} from '@/components/agents/useAgentBuilderForm'
import { fakeApi, type FakeRoute, jsonResponse } from '@/test/fake-api'
import { agentConfigModel, fakeId } from '@/test/fixtures'
import { enableReactActEnvironment } from '@/test/react-act'

const alwaysAllowProfile: ToolPermissionProfile = {
  default_permission: { mode: 'always_allow', parameters: {} },
  permission_modes: [
    {
      name: 'always_allow',
      label: 'Always allow',
      description: 'Always allow.',
      parameters_schema: {},
    },
  ],
}
const catalog: ToolCatalog = {
  built_in_tools: [],
  custom_tool_permissions: alwaysAllowProfile,
  mcp_tool_permissions: alwaysAllowProfile,
}
let container: HTMLDivElement
let root: Root
let Providers: ReturnType<typeof testProviders>
let restoreActEnvironment: () => void
beforeAll(() => {
  restoreActEnvironment = enableReactActEnvironment()
})
afterAll(() => {
  restoreActEnvironment()
})
beforeEach(() => {
  Providers = testProviders([])
  container = document.createElement('div')
  document.body.append(container)
  root = createRoot(container)
})
afterEach(() => {
  act(() => {
    root.unmount()
  })
  container.remove()
})
function testProviders(routes: FakeRoute[]) {
  const api = fakeApi(routes)
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', maxRetries: 0 })
  client.setConfig({ fetch: api.fetch })
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return function Providers({ children }: { children: ReactNode }) {
    return (
      <OmnaraClientProvider client={client}>
        <QueryClientProvider client={queryClient}>{children}</QueryClientProvider>
      </OmnaraClientProvider>
    )
  }
}
async function renderAndFlush(node: ReactNode) {
  await act(async () => {
    root.render(<Providers>{node}</Providers>)
    await new Promise((resolve) => setTimeout(resolve, 0))
  })
}

function ReloadedToolHarness({ source }: { source: string }) {
  const session = createBasicConfigSession(source, 'yaml')
  const form = useAgentBuilderForm(session, undefined, {
    orgId: 'org-test',
    projectId: 'project-test',
  })
  return (
    <>
      <output>{form.problems.join(' ')}</output>
      <button
        type="button"
        onClick={() => {
          form.setTools([
            {
              name: 'message_agent',
              permission: null,
              config: { agent_ids: ['agt_aaaaaaaaaaaaaaaaaaaaaaaaae'] },
            },
          ])
        }}
      >
        Configure
      </button>
      <button
        type="button"
        onClick={() => {
          form.reset(session.initialDraft)
        }}
      >
        Reload
      </button>
    </>
  )
}

it.each([
  '{}',
  '{config: {}}',
  '{config: {agent_ids: []}}',
  '{config: {agent_ids: [' + Array(101).fill('agt_aaaaaaaaaaaaaaaaaaaaaaaaae').join(',') + ']}}',
])('requires tool settings after loading %s from YAML', async (entry) => {
  const requests: string[] = []
  Providers = testProviders([
    {
      method: 'GET',
      path: '/api/v1/tool-catalog',
      respond: () =>
        Response.json({
          ...catalog,
          built_in_tools: [
            {
              name: 'message_agent',
              description: 'Send a message.',
              ...alwaysAllowProfile,
              config_schema: {
                type: 'object',
                required: ['agent_ids'],
                properties: { agent_ids: { type: 'array', minItems: 1, maxItems: 100 } },
              },
            },
          ],
        }),
    },
    {
      method: 'POST',
      path: '/api/v1/orgs/org-test/projects/project-test/agent-configs/tools',
      respond: ({ body }) => {
        requests.push(JSON.stringify(body))
        return jsonResponse({ tools: [] })
      },
    },
  ])
  await renderAndFlush(
    <ReloadedToolHarness
      source={`instruction: Coordinate agents.\nmodel: {provider_config: openai, name: primary}\ntools:\n  message_agent: ${entry}\n`}
    />,
  )
  await vi.waitFor(() => {
    expect(container.querySelector('output')?.textContent).toContain('Complete its configuration.')
    expect(requests.length).toBeGreaterThan(0)
    expect(requests.every((request) => !request.includes('message_agent'))).toBe(true)
  })
  act(() => {
    container.querySelector('button')?.click()
  })
  expect(container.querySelector('output')?.textContent).toBe('')
  await vi.waitFor(() => {
    expect(requests.at(-1)).toContain('message_agent')
  })
  act(() => {
    container.querySelectorAll('button')[1]?.click()
  })
  expect(container.querySelector('output')?.textContent).toContain('Complete its configuration.')
})

it.each([undefined, {}])('selects project agents independently with config %j', async (config) => {
  const requests: URL[] = []
  const targetId = 'agt_aaaaaaaaaaaaaaaaaaaaaaaaae'
  const profileId = 'aprf_aaaaaaaaaaaaaaaaaaaaaaaaae'
  Providers = testProviders([
    {
      method: 'GET',
      path: '/api/v1/orgs/org-test/projects/project-test/agents',
      respond: ({ url }) => {
        requests.push(url)
        return jsonResponse({
          data: [targetId, 'agt_aaaaaaaaaaaaaaaaaaaaaaaaai'].map((id, index) => ({
            id,
            org_id: fakeId('org'),
            project_id: fakeId('proj'),
            name: 'Reviewer',
            state: index === 0 ? 'active' : 'archived',
            created_at: '2026-01-01T00:00:00Z',
            updated_at: '2026-01-01T00:00:00Z',
          })),
          next_cursor: null,
        })
      },
    },
    {
      method: 'GET',
      path: '/api/v1/orgs/org-test/projects/project-test/agent-profiles',
      respond: () =>
        jsonResponse({
          data: [
            {
              id: profileId,
              name: 'support',
              org_id: fakeId('org'),
              project_id: fakeId('proj'),
              created_at: '2026-01-01T00:00:00Z',
              updated_at: '2026-01-01T00:00:00Z',
              current_config_id: fakeId('acfg'),
              current_generation: 1,
              current_config: {
                id: fakeId('acfg'),
                org_id: fakeId('org'),
                project_id: fakeId('proj'),
                effective_definition_hash: 'hash',
                created_at: '2026-01-01T00:00:00Z',
                model: agentConfigModel(),
              },
            },
          ],
          next_cursor: null,
        }),
    },
  ])
  const onToolsChange = vi.fn()
  const tools = [
    { name: 'message_agent', permission: null, config },
    {
      name: 'read_agent_events',
      permission: null,
      config: { agent_ids: ['agt_aaaaaaaaaaaaaaaaaaaaaaaaai'] },
    },
  ]
  const agentCatalog: ToolCatalog = {
    ...catalog,
    built_in_tools: tools.map(({ name }) => ({
      name,
      description: name,
      ...alwaysAllowProfile,
      config_schema: {
        properties: {
          agent_ids: {
            'x-omnara-control': 'agents',
            maxItems: name === 'read_agent_events' ? 1 : 100,
          },
          agent_profile_ids: { 'x-omnara-control': 'agent_profiles', maxItems: 100 },
        },
      },
    })),
  }
  function PickerForm() {
    const [value, setValue] = useState<BasicTool[]>(tools)
    return (
      <AgentConfigToolsField
        scope={{ orgId: 'org-test', projectId: 'project-test' }}
        catalog={agentCatalog}
        tools={value}
        onToolsChange={(next) => {
          onToolsChange(next)
          setValue(next)
        }}
      />
    )
  }
  await renderAndFlush(<PickerForm />)
  await vi.waitFor(() => {
    expect(requests).toHaveLength(1)
    expect(container.textContent).toContain('Reviewer (agt_aaaaaaaaaaaaaaaaaaaaaaaaai) · archived')
  })
  expect(requests[0]?.searchParams.get('include_subagents')).not.toBe('true')
  const readPicker = container.querySelectorAll('input[role="combobox"]')[2]
  act(() => {
    readPicker?.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true }))
  })
  await vi.waitFor(() => {
    expect(document.body.textContent).toContain('Remove a selected agent to select another.')
    expect(document.querySelector('[role="option"]')).toBeNull()
  })
  act(() => {
    readPicker?.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
  })
  act(() => {
    container
      .querySelector('input[role="combobox"]')
      ?.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true }))
  })
  await vi.waitFor(() => {
    expect(document.querySelector('[role="option"]')?.textContent).toContain(
      `Reviewer (${targetId})`,
    )
  })
  act(() => {
    document.querySelector<HTMLElement>('[role="option"]')?.click()
  })
  expect(onToolsChange).toHaveBeenLastCalledWith([
    { ...tools[0], config: { agent_ids: [targetId] }, configDraft: undefined },
    tools[1],
  ])
  act(() => {
    container
      .querySelector('input[role="combobox"]')
      ?.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))
  })
  const profiles = container.querySelectorAll('input[role="combobox"]')[1]
  act(() => {
    profiles?.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true }))
  })
  await vi.waitFor(() => {
    expect(document.querySelector('[role="option"]')?.textContent).toContain(
      `support (${profileId})`,
    )
  })
  act(() => {
    document.querySelector<HTMLElement>('[role="option"]')?.click()
  })
  expect(onToolsChange).toHaveBeenLastCalledWith([
    {
      ...tools[0],
      config: { agent_ids: [targetId], agent_profile_ids: [profileId] },
      configDraft: undefined,
    },
    tools[1],
  ])
})

it('lets the user remove settings from a tool without a configuration schema', async () => {
  const tool = { name: 'web_search', permission: null, config: {} }
  const onChange = vi.fn()
  expect(toolConfigValid(tool)).toBe(false)
  await renderAndFlush(<AgentToolConfigField tool={tool} onChange={onChange} />)
  expect(container.querySelector('[role="alert"]')?.textContent).toContain(
    'does not accept configuration',
  )
  act(() => {
    container.querySelector('button')?.click()
  })
  expect(onChange).toHaveBeenCalledWith({ config: undefined, configDraft: undefined })
  expect(toolConfigValid({ ...tool, config: undefined })).toBe(true)
})

function GenericToolConfigHarness() {
  const [tool, setTool] = useState<BasicTool>({
    name: 'configurable',
    permission: null,
    config: { limit: 3 },
  })
  return (
    <>
      <AgentToolConfigField
        tool={tool}
        schema={{ type: 'object', required: ['limit'] }}
        onChange={(patch) => {
          setTool((current) => ({ ...current, ...patch }))
        }}
      />
      <output>{JSON.stringify(tool.config)}</output>
      <button
        type="button"
        onClick={() => {
          setTool({ name: 'configurable', permission: null, config: { limit: 3 } })
        }}
      >
        Reset
      </button>
    </>
  )
}

it('keeps JSON whitespace while editing and preserves settings through invalid drafts', async () => {
  await renderAndFlush(<GenericToolConfigHarness />)
  const input = container.querySelector('textarea')
  const setValue = (value: string) => {
    act(() => {
      Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value')?.set?.call(
        input,
        value,
      )
      input?.dispatchEvent(new InputEvent('input', { bubbles: true }))
    })
  }
  setValue('{ "limit": 4 }\n  ')
  expect(input?.value).toBe('{ "limit": 4 }\n  ')
  expect(container.querySelector('output')?.textContent).toBe('{"limit":4}')
  setValue('{ "limit": ')
  expect(input?.value).toBe('{ "limit": ')
  expect(input?.getAttribute('aria-invalid')).toBe('true')
  expect(container.querySelector('output')?.textContent).toBe('{"limit":4}')
  act(() => {
    container.querySelector('button')?.click()
  })
  expect(input?.value).toBe(JSON.stringify({ limit: 3 }, null, 2))
  expect(input?.getAttribute('aria-invalid')).toBe('false')
  setValue('{ "limit": 5 }')
  expect(input?.getAttribute('aria-invalid')).toBe('false')
  expect(container.querySelector('output')?.textContent).toBe('{"limit":5}')
  setValue('{}\n  ')
  expect(input?.value).toBe('{}\n  ')
  expect(input?.getAttribute('aria-invalid')).toBe('true')
  expect(container.querySelector('output')?.textContent).toBe('{}')
})
