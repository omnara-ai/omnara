/** @vitest-environment happy-dom */

// The chat import starts after the detail queries resolve, potentially after dynamicImportSettled.
import './AgentPanelChat'

import { schemas } from '@omnara/sdk'
import { act } from 'react'
import { expect, it, vi } from 'vitest'

import { waitForUI } from '@/test/secret-editor'

import { dom, mountPanel, nextUserID, type PanelHistory } from './agent-panel-test-fixture'

function overviewPrompt() {
  const field = dom.container.querySelector<HTMLInputElement>('input[placeholder="Ask Omnara…"]')
  if (!field?.form) throw new Error('Missing Overview assistant form')
  return { field, form: field.form }
}

function fill(field: HTMLInputElement | HTMLTextAreaElement, value: string) {
  const prototype =
    field instanceof HTMLInputElement ? HTMLInputElement.prototype : HTMLTextAreaElement.prototype
  act(() => {
    Object.getOwnPropertyDescriptor(prototype, 'value')?.set?.call(field, value)
    field.dispatchEvent(new Event('input', { bubbles: true }))
  })
}

it.each([undefined, 'agent', 'project'] as const)(
  'closes a local send after a detail refetch error (prior access denial: %s)',
  async (denied) => {
    const { api, agentPath, button, refreshPanel, open } = await mountPanel({
      history: { inputKind: 'config_change', hasOlder: false },
    })
    await open()
    await waitForUI(() => {
      expect(button('What is Omnara?').disabled).toBe(false)
    })
    act(() => {
      button('What is Omnara?').click()
    })
    const inputs = () => api.requestsTo('POST', `${agentPath}/inputs`)
    await waitForUI(() => {
      expect(inputs()).toHaveLength(1)
    })
    const key = inputs()[0]?.headers.get('Idempotency-Key')
    expect(key).toBeTruthy()
    if (denied != null) await refreshPanel(403, denied)
    await refreshPanel(503, 'agent')
    await waitForUI(() => {
      if (denied != null) {
        expect(dom.container.querySelector('textarea')).toBeNull()
      } else {
        expect(dom.container.querySelector('textarea')?.disabled).toBe(true)
      }
    })
    act(() => {
      button('Close assistant').click()
    })
    await waitForUI(() => {
      expect(button('Assistant').getAttribute('aria-expanded')).toBe('false')
      const cancels = api.requestsTo('POST', `${agentPath}/cancel`)
      expect(cancels.map((request) => request.body)).toEqual(
        denied == null ? [{ for_input_idempotency_key: key }] : [],
      )
    })
  },
)

it('loads the selected assistant and its project directly', async () => {
  const { api, projectPath, projectsPath, titles, open } = await mountPanel()
  await open()
  await waitForUI(() => {
    expect(titles()).toEqual(['Omnara assistant'])
  })
  expect(api.requestsTo('GET', projectPath)).toHaveLength(1)
  expect(api.requestsTo('GET', projectsPath)).toHaveLength(0)
})

it('keeps the conversation read-only in a project the member cannot operate', async () => {
  const { titles, open } = await mountPanel({
    canOperate: false,
    history: { inputKind: 'config_change', hasOlder: false },
  })
  await open()
  await waitForUI(() => {
    expect(titles()).toEqual(['Omnara assistant'])
    expect(dom.container.textContent).toContain('How can I help?')
  })
  expect(dom.container.querySelector('textarea')?.disabled).toBe(true)
})

it.each(['project', 'agent'] as const)(
  'gates sending on the %s read and preserves the draft during a failed refresh',
  async (resource) => {
    const { status, button, refreshPanel, retry, open } = await mountPanel({
      history: { inputKind: 'config_change', hasOlder: false },
    })
    status[resource] = 503
    await open()
    await waitForUI(() => {
      expect(button('Try again')).toBeDefined()
      expect(dom.container.querySelector('textarea:enabled')).toBeNull()
    })
    status[resource] = 200
    retry()
    await waitForUI(() => {
      expect(dom.container.querySelector('textarea')?.disabled).toBe(false)
    })
    const composer = dom.container.querySelector('textarea')
    if (!composer) throw new Error('Missing composer')
    fill(composer, 'My draft')
    await refreshPanel(503, resource)
    await waitForUI(() => {
      expect(composer.isConnected).toBe(true)
      expect(composer.disabled).toBe(true)
      expect(composer.placeholder).toBe('Message the agent…')
      expect(button('Try again')).toBeDefined()
    })
    status[resource] = 200
    retry()
    await waitForUI(() => {
      expect(dom.container.querySelector('textarea')?.value).toBe('My draft')
      expect(composer.disabled).toBe(false)
    })
  },
)

it('keeps the history of an archived assistant available', async () => {
  const { historyRequests, open } = await mountPanel({ archived: true })
  await open()
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('This agent is archived.')
    expect(historyRequests()).toHaveLength(1)
  })
  expect(dom.container.querySelector('textarea')).toBeNull()
})

it.each([
  ['agent', 403],
  ['agent', 404],
  ['project', 403],
] as const)(
  'offers setup after one membership refresh when the selected %s answers %i',
  async (resource, denial) => {
    const { api, membershipPath, status, setConnected, open } = await mountPanel()
    setConnected(false)
    status[resource] = denial
    await open()
    await waitForUI(() => {
      expect(dom.container.querySelector('dialog h2')?.textContent).toBe('Set up your assistant')
    })
    expect(api.requestsTo('GET', membershipPath)).toHaveLength(1)
  },
)

it.each([
  { resource: 'agent', other: 'project', denial: 403 },
  { resource: 'project', other: 'agent', denial: 404 },
] as const)(
  'unmounts chat when $resource returns $denial until both reads succeed',
  async ({ resource, other, denial }) => {
    const { status, historyRequests, button, refreshPanel, retry, open } = await mountPanel()
    await open()
    await waitForUI(() => {
      expect(historyRequests()).toHaveLength(1)
    })
    await refreshPanel(denial, resource)
    await waitForUI(() => {
      expect(historyRequests()[0]?.signal.aborted).toBe(true)
    })
    await refreshPanel(503, resource)
    expect(historyRequests()).toHaveLength(1)
    await refreshPanel(403, other)
    await refreshPanel(200, resource)
    expect(historyRequests()).toHaveLength(1)
    expect(button('Try again')).toBeDefined()
    status[other] = 200
    retry()
    await waitForUI(() => {
      expect(historyRequests()).toHaveLength(2)
    })
  },
)

it('retries membership and returns to setup when the missing assistant was disconnected', async () => {
  const { status, historyRequests, button, refreshPanel, setConnected, retry, open } =
    await mountPanel()
  await open()
  await waitForUI(() => {
    expect(historyRequests()).toHaveLength(1)
  })
  await refreshPanel(503)
  await refreshPanel(404, 'agent')
  await waitForUI(() => {
    expect(historyRequests()[0]?.signal.aborted).toBe(true)
    expect(button('Try again')).toBeDefined()
  })
  setConnected(false)
  status.membership = 200
  retry()
  await waitForUI(() => {
    expect(dom.container.querySelector('dialog h2')?.textContent).toBe('Set up your assistant')
  })
  expect(historyRequests()).toHaveLength(1)
})

it.each([401, 403, 404])(
  'keeps chat mounted on a temporary refresh failure and drops it on a %i',
  async (denial) => {
    const { historyRequests, button, refreshPanel, open } = await mountPanel()
    await open()
    await waitForUI(() => {
      expect(historyRequests()).toHaveLength(1)
    })
    const header = button('Assistant settings')
    await refreshPanel(503)
    expect(button('Assistant settings')).toBe(header)
    expect(historyRequests()[0]?.signal.aborted).toBe(false)
    await refreshPanel(denial)
    await waitForUI(() => {
      expect(dom.container.querySelector('[aria-label="Assistant settings"]')).toBeNull()
      expect(historyRequests()[0]?.signal.aborted).toBe(true)
    })
    await refreshPanel(503)
    expect(dom.container.querySelector('[aria-label="Assistant settings"]')).toBeNull()
    expect(historyRequests()).toHaveLength(1)
    await refreshPanel(200)
    await waitForUI(() => {
      expect(button('Assistant settings')).toBeDefined()
    })
  },
)

it.each(['config_change', 'control'] as const)(
  'shows pagination without starter prompts for a partial %s history',
  async (inputKind) => {
    const { button, open } = await mountPanel({ history: { inputKind, hasOlder: true } })
    await open()
    await waitForUI(() => {
      expect(button('Load earlier messages')).toBeDefined()
    })
    expect(dom.container.textContent).not.toContain('How can I help?')
  },
)

it('offers starter prompts when setup is the entire history', async () => {
  const { open } = await mountPanel({ history: { inputKind: 'config_change', hasOlder: false } })
  await open()
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('How can I help?')
  })
})

it('opens the conversation from Overview and returns focus to its launcher', async () => {
  const { button, setConnected, refreshPanel } = await mountPanel({ overview: true })
  const launch = button('Open assistant')
  act(() => {
    launch.click()
  })
  const dialog = dom.container.querySelector('dialog')
  expect(dialog?.open).toBe(true)
  expect(overviewPrompt().form.closest('[inert]')).not.toBeNull()
  act(() => {
    button('Close assistant').click()
  })
  await waitForUI(() => {
    expect(dialog?.open).toBe(false)
  })
  expect(document.activeElement).toBe(launch)
  setConnected(false)
  await refreshPanel(200)
  await waitForUI(() => {
    expect(button('Set up assistant')).toBeDefined()
    expect(dom.container.querySelector('[placeholder="Ask Omnara…"]')).toBeNull()
  })
})

it('sends the Overview question once with the current page context', async () => {
  const { api, agentPath, router } = await mountPanel({
    overview: true,
    history: { inputKind: 'config_change', hasOlder: false },
  })
  const { field, form } = overviewPrompt()
  fill(field, '  ')
  act(() => {
    form.requestSubmit()
  })
  expect(dom.container.querySelector('dialog')?.open).toBe(false)

  fill(field, '  Show me  my usage.  ')
  act(() => {
    form.requestSubmit()
  })
  await act(() => vi.dynamicImportSettled())
  const inputs = () => api.requestsTo('POST', `${agentPath}/inputs`)
  await waitForUI(() => {
    expect(inputs()).toHaveLength(1)
    const { content_blocks: blocks } = schemas.zCreateAgentInputRequest.parse(inputs()[0]?.body)
    const [context, ...messages] = blocks
    expect(context).toMatchObject({ type: 'text', metadata: { omnara_hidden: 'true' } })
    expect(context?.type === 'text' && context.text).toContain('"pathname":"/"')
    expect(messages).toEqual([{ type: 'text', text: 'Show me  my usage.' }])
  })
  const composer = dom.container.querySelector('dialog[open] textarea')
  expect(composer).not.toBeNull()
  for (const to of ['/agents', '/'] as const) {
    await act(() => router.navigate({ to }))
    expect(dom.container.querySelector('dialog[open] textarea')).toBe(composer)
    expect(overviewPrompt().form.inert).toBe(true)
  }
  expect(inputs()).toHaveLength(1)
})

it('switches the closed launcher across routes and keeps the Overview draft', async () => {
  const { button, project, router } = await mountPanel({ overview: true })
  const { field, form } = overviewPrompt()
  const orb = button('Assistant')
  expect(form.inert).toBe(false)
  expect(orb.inert).toBe(true)
  fill(field, 'Show my usage')
  await act(() => router.navigate({ to: '/agents' }))
  expect(form.isConnected).toBe(true)
  expect(form.inert).toBe(true)
  expect(orb.inert).toBe(false)
  await act(() =>
    router.navigate({ to: '/projects/$projectId', params: { projectId: project.id } }),
  )
  expect(overviewPrompt().form).toBe(form)
  expect(field.value).toBe('Show my usage')
  expect(form.inert).toBe(false)
  expect(orb.inert).toBe(true)
  await act(() => router.navigate({ to: '/' }))
  expect(overviewPrompt().field.value).toBe('Show my usage')
  expect(form.inert).toBe(false)
  expect(orb.inert).toBe(true)
})

it.each(['close', 'navigate'] as const)(
  'preserves the unsent Overview draft on %s before history loads',
  async (action) => {
    let loadHistory!: (page: PanelHistory) => void
    const history = new Promise<PanelHistory>((resolve) => {
      loadHistory = resolve
    })
    const { api, agentPath, button, historyRequests, router } = await mountPanel({
      overview: true,
      history,
    })
    const { field, form } = overviewPrompt()
    fill(field, 'Show me  my usage.')
    act(() => {
      form.requestSubmit()
    })
    await act(() => vi.dynamicImportSettled())
    await waitForUI(() => {
      expect(historyRequests()).toHaveLength(1)
    })
    if (action === 'close') {
      act(() => {
        button('Close assistant').click()
      })
      await waitForUI(() => {
        expect(dom.container.querySelector('dialog')?.open).toBe(false)
      })
      act(() => {
        button('Open assistant').click()
      })
    } else {
      await act(() => router.navigate({ to: '/agents' }))
    }
    loadHistory({ inputKind: 'config_change', hasOlder: false })
    await waitForUI(() => {
      expect(button('What is Omnara?').disabled).toBe(false)
    })
    await act(() => router.navigate({ to: '/' }))
    expect(api.requestsTo('POST', `${agentPath}/inputs`)).toHaveLength(0)
    expect(overviewPrompt().field.value).toBe('Show me  my usage.')
  },
)

it('requires a new submit when a read-only member gains permission to message the assistant', async () => {
  const { api, agentPath, button, project, refreshPanel } = await mountPanel({
    overview: true,
    canOperate: false,
    history: { inputKind: 'config_change', hasOlder: false },
  })
  const { field, form } = overviewPrompt()
  fill(field, 'Show me my usage.')
  act(() => {
    form.requestSubmit()
  })
  await act(() => vi.dynamicImportSettled())
  await waitForUI(() => {
    expect(dom.container.querySelector('dialog textarea')?.getAttribute('placeholder')).toContain(
      'permission',
    )
  })
  project.access.can_operate = true
  await refreshPanel(200, 'project')
  await waitForUI(() => {
    expect(button('What is Omnara?').disabled).toBe(false)
  })
  expect(api.requestsTo('POST', `${agentPath}/inputs`)).toHaveLength(0)
  expect(overviewPrompt().field.value).toBe('Show me my usage.')
})

it.each(['icon', 'header'])(
  'restores a resized window without taking focus, then resets it using the %s',
  async (source) => {
    const { button } = await mountPanel({
      savedWindow: JSON.stringify({
        open: true,
        position: null,
        size: { width: 360, height: 420 },
      }),
    })
    const dialog = dom.container.querySelector('dialog')
    expect(dialog?.open).toBe(true)
    expect(dialog?.style.height).toBe('420px')
    expect(document.activeElement).toBe(document.body)
    const reset = button('Reset size and position')
    expect(reset.textContent.trim()).toBe('')
    act(() => {
      if (source === 'icon') reset.click()
      else button('Move assistant').dispatchEvent(new MouseEvent('dblclick', { bubbles: true }))
    })
    expect(reset.isConnected).toBe(false)
    expect(document.activeElement).toBe(button('Move assistant'))
    expect(dialog?.style.cssText).toBe('')
  },
)

it.each([
  ['me', 'membership'],
  ['membership', 'me'],
] as const)(
  'gives the next user on this tab their own panel when the %s read shows the switch first',
  async (first, other) => {
    const { api, org, membershipPath, status, signInElsewhere, refreshPanel, retry } =
      await mountPanel({
        history: { inputKind: 'config_change', hasOlder: false },
        savedWindow: JSON.stringify({
          open: true,
          position: null,
          size: { width: 360, height: 420 },
        }),
      })
    sessionStorage.setItem(
      `omnara:assistant-window:${nextUserID}:${org.id}`,
      JSON.stringify({ open: true, position: null, size: null }),
    )
    const panel = () => dom.container.querySelector('dialog')
    const composer = () => dom.container.querySelector('textarea')
    await waitForUI(() => {
      expect(composer()?.disabled).toBe(false)
    })
    const field = composer()
    if (!field) throw new Error('Missing composer')
    fill(field, 'My draft')
    signInElsewhere()
    status[other] = 503
    await refreshPanel(200, first)
    await waitForUI(() => {
      expect(panel()?.textContent).toContain('Could not load your assistant.')
    })
    status[other] = 200
    retry()
    await waitForUI(() => {
      expect(composer()?.disabled).toBe(false)
    })
    expect(composer()?.value).toBe('')
    expect(panel()?.style.height).toBe('')
    const reads = { me: '/api/v1/me', membership: membershipPath }
    expect(api.requestsTo('GET', reads[first])).toHaveLength(3)
    expect(api.requestsTo('GET', reads[other])).toHaveLength(2)
  },
)

it('starts closed when the saved window is unreadable', async () => {
  const { button } = await mountPanel({ savedWindow: '{"open":true' })
  expect(button('Assistant').getAttribute('aria-expanded')).toBe('false')
})

it('loads chat only after opening and honors disconnect even when revalidation fails', async () => {
  const { api, historyRequests, button, refreshPanel, open } = await mountPanel()
  expect(api.requests).toHaveLength(0)
  await open()
  await waitForUI(() => {
    expect(historyRequests()).toHaveLength(1)
  })
  expect(historyRequests()[0]?.signal.aborted).toBe(false)
  act(() => {
    button('Assistant settings').click()
  })
  await act(() => vi.dynamicImportSettled())
  await waitForUI(() => {
    expect(button('Disconnect')).toBeDefined()
  })
  await refreshPanel(503)
  act(() => {
    button('Disconnect').click()
  })
  await waitForUI(() => {
    expect(historyRequests()[0]?.signal.aborted).toBe(true)
  })
})

it('closes settings once the slot they were opened for has changed', async () => {
  const { button, setConnected, refreshPanel, open } = await mountPanel()
  await open()
  act(() => {
    button('Assistant settings').click()
  })
  expect(button('Assistant settings').getAttribute('aria-pressed')).toBe('true')
  setConnected(false)
  await refreshPanel(200)
  await waitForUI(() => {
    expect(dom.container.querySelector('[aria-label="Assistant settings"]')).toBeNull()
  })
  setConnected(true)
  await refreshPanel(200)
  await waitForUI(() => {
    expect(button('Assistant settings').getAttribute('aria-pressed')).toBe('false')
  })
})

it('keeps the agent picker accessible when the selected conversation fails to load', async () => {
  const { button, open } = await mountPanel({ actorsUnavailable: true })
  await open()
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Could not load your assistant.')
  })
  act(() => {
    button('Assistant settings').click()
  })
  await act(() => vi.dynamicImportSettled())
  await waitForUI(() => {
    expect(button('Connect existing').getAttribute('aria-pressed')).toBe('true')
    expect(dom.container.querySelector('[aria-label="Assistant history"]')).not.toBeNull()
  })
  expect(button('Disconnect')).toBeDefined()
})
