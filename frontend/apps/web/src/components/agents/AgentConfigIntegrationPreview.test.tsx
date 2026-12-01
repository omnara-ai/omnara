/** @vitest-environment happy-dom */
import { OmnaraClientProvider } from '@omnara/react'
import { createOmnaraClient, schemas } from '@omnara/sdk'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act } from 'react'
import { createRoot } from 'react-dom/client'
import { expect, it } from 'vitest'
import { parse } from 'yaml'
import { z } from 'zod'

import { fakeApi, jsonResponse } from '@/test/fake-api'
import { fakeId } from '@/test/fixtures'
import { enableReactActEnvironment } from '@/test/react-act'
import { waitForUI } from '@/test/secret-editor'

import { createBasicConfigSession, useAgentBuilderForm } from './useAgentBuilderForm'

it('sends integration selection to preview and exposes the resolver issue to the builder', async () => {
  const tool = { permission: { mode: 'always_ask' }, deferred: true }
  const scope = { orgId: fakeId('org'), projectId: fakeId('proj') }
  const source = JSON.stringify({ instruction: 'Review', tools: { int__chat__post_message: tool } })
  const permissions = {
    default_permission: { mode: 'always_allow', parameters: {} },
    permission_modes: [],
  }
  const api = fakeApi([
    {
      method: 'GET',
      path: '/api/v1/tool-catalog',
      respond: () =>
        jsonResponse({
          built_in_tools: [],
          custom_tool_permissions: permissions,
          mcp_tool_permissions: permissions,
        }),
    },
    {
      method: 'POST',
      path: `/api/v1/orgs/${scope.orgId}/projects/${scope.projectId}/agent-configs/tools`,
      respond: ({ body }) => {
        const request = schemas.zResolveAgentConfigToolsRequest.parse(body)
        expect(parse(z.string().parse(request.source))).toHaveProperty(
          'tools.int__chat__post_message',
          tool,
        )
        return jsonResponse(
          {
            code: 'invalid_request',
            error: 'Invalid integration tool',
            issues: [{ path: '/tools/int__chat__post_message', message: 'Integration not found' }],
          },
          400,
        )
      },
    },
  ])
  function Builder() {
    const form = useAgentBuilderForm(createBasicConfigSession(source, 'yaml'), undefined, scope)
    return <output>{form.toolsError ? form.toolsErrorMessage : 'Resolving tools'}</output>
  }
  const client = createOmnaraClient({ baseUrl: 'https://omnara.test/api/v1', fetch: api.fetch })
  const cache = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const container = document.createElement('div')
  const root = createRoot(container)
  const restore = enableReactActEnvironment()
  try {
    act(() => {
      root.render(
        <OmnaraClientProvider client={client}>
          <QueryClientProvider client={cache}>
            <Builder />
          </QueryClientProvider>
        </OmnaraClientProvider>,
      )
    })
    await waitForUI(() => {
      expect(container.textContent).toContain(
        'tools.int__chat__post_message: Integration not found',
      )
    })
    expect(
      api.requestsTo(
        'POST',
        `/api/v1/orgs/${scope.orgId}/projects/${scope.projectId}/agent-configs/tools`,
      ),
    ).toHaveLength(1)
  } finally {
    act(() => {
      root.unmount()
    })
    cache.clear()
    restore()
  }
})
