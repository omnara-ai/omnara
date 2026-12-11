/** @vitest-environment happy-dom */

// The chat import starts after the detail queries resolve, potentially after dynamicImportSettled.
import './AgentPanelChat'

import { schemas } from '@omnara/sdk'
import { createControlledPromise } from '@tanstack/react-router'
import { act } from 'react'
import { expect, it, vi } from 'vitest'

import { waitForUI } from '@/test/secret-editor'

import { dom, mountPanel, nextUserID } from './agent-panel-test-fixture'
import { assistantShortcut } from './useAssistantShortcut'

function overviewPrompt() {
  const field = dom.container.querySelector<HTMLInputElement>(
    'input[placeholder="Ask Omnara assistant…"]',
  )
  const send = field?.form?.querySelector<HTMLButtonElement>('button[type="submit"]')
  if (!field?.form || !send) throw new Error('Missing Overview assistant form')
  return { field, form: field.form, send }
}

function click(button: HTMLButtonElement) {
  act(() => {
    button.click()
  })
}

function pressShortcut() {
  const metaKey = assistantShortcut === 'Meta+K'
  document.activeElement?.dispatchEvent(
    new KeyboardEvent('keydown', { key: 'k', bubbles: true, metaKey, ctrlKey: !metaKey }),
  )
}

function fill(field: HTMLInputElement | HTMLTextAreaElement, value: string) {
  const prototype =
    field instanceof HTMLInputElement ? HTMLInputElement.prototype : HTMLTextAreaElement.prototype
  act(() => {
    field.focus()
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

it('keeps the Overview draft until the member can operate the assistant and presses Send again', async () => {
  const { api, agentPath, button, project, refreshPanel } = await mountPanel({
    overview: true,
    canOperate: false,
    history: { inputKind: 'config_change', hasOlder: false },
  })
  const { field, form, send } = overviewPrompt()
  fill(field, 'My question')
  await waitForUI(() => {
    expect(dom.container.querySelector('textarea')?.placeholder).toContain('permission')
  })
  expect(send.disabled).toBe(true)
  act(() => {
    form.requestSubmit()
    button('Open chat').click()
  })
  expect(dom.container.querySelector('dialog[open] textarea:disabled')).not.toBeNull()
  act(() => {
    button('Close assistant').click()
  })
  project.access.can_operate = true
  await refreshPanel(200, 'project')
  await waitForUI(() => {
    expect(send.disabled).toBe(false)
  })
  expect(field.value).toBe('My question')
  expect(api.requestsTo('POST', `${agentPath}/inputs`)).toHaveLength(0)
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

it.each([
  ['me', 401],
  ['membership', 401],
  ['membership', 403],
  ['membership', 404],
] as const)(
  'keeps chat through a temporary failure but hides it after %s returns %i',
  async (resource, denial) => {
    const { historyRequests, button, refreshPanel, open } = await mountPanel()
    await open()
    await waitForUI(() => {
      expect(historyRequests()).toHaveLength(1)
    })
    const header = button('Assistant settings')
    await refreshPanel(503, resource)
    expect(button('Assistant settings')).toBe(header)
    expect(historyRequests()[0]?.signal.aborted).toBe(false)
    await refreshPanel(denial, resource)
    await waitForUI(() => {
      expect(dom.container.querySelector('[aria-label="Assistant settings"]')).toBeNull()
      expect(historyRequests()[0]?.signal.aborted).toBe(true)
    })
    await refreshPanel(503, resource)
    expect(dom.container.querySelector('[aria-label="Assistant settings"]')).toBeNull()
    expect(historyRequests()).toHaveLength(1)
    await refreshPanel(200, resource)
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

it('toggles chat from Overview with the keyboard into the composer and returns focus to the prompt', async () => {
  const { button, setConnected, refreshPanel } = await mountPanel({
    overview: true,
    history: { inputKind: 'config_change', hasOlder: false },
  })
  const { field } = overviewPrompt()
  const composer = () => dom.container.querySelector('textarea')
  expect(button('Open chat').getAttribute('aria-keyshortcuts')).toMatch(/^(Meta|Control)\+K$/)
  act(() => {
    field.focus()
    pressShortcut()
  })
  const dialog = dom.container.querySelector('dialog')
  expect(dialog?.open).toBe(true)
  expect(overviewPrompt().form.closest('[inert]')).not.toBeNull()
  await waitForUI(() => {
    expect(document.activeElement).toBe(composer())
  })
  const toggleClosed = async (returnTo: HTMLElement = field) => {
    act(() => {
      pressShortcut()
    })
    await waitForUI(() => {
      expect(dialog?.open).toBe(false)
    })
    expect(document.activeElement).toBe(returnTo)
  }
  await toggleClosed()
  act(() => {
    pressShortcut()
  })
  expect(document.activeElement).toBe(composer())
  await toggleClosed()
  await refreshPanel(503, 'agent')
  act(() => {
    pressShortcut()
  })
  act(() => {
    button('Close assistant').click()
  })
  await waitForUI(() => {
    expect(dialog?.open).toBe(false)
  })
  act(() => {
    button('Open chat').click()
  })
  await refreshPanel(200, 'agent')
  expect(composer()?.disabled).toBe(false)
  expect(document.activeElement).toBe(dialog)
  await toggleClosed(button('Open chat'))
  setConnected(false)
  await refreshPanel(200)
  await waitForUI(() => {
    expect(button('Set up assistant')).toBeDefined()
    expect(dom.container.querySelector('[placeholder="Ask Omnara assistant…"]')).toBeNull()
  })
})

it('sends only on a fresh submit after history recovers, using the page visible at that instant', async () => {
  const { api, agentPath, button, retry, status } = await mountPanel({
    overview: true,
    history: { inputKind: 'config_change', hasOlder: false },
  })
  const { field, form, send } = overviewPrompt()
  status.history = 404
  fill(field, 'Explain this page')
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Conversation unavailable')
  })
  expect(send.disabled).toBe(true)
  act(() => {
    form.requestSubmit()
  })
  act(() => {
    pressShortcut()
  })
  status.history = 200
  retry()
  await waitForUI(() => {
    expect(dom.container.querySelector('textarea')?.disabled).toBe(false)
  })
  act(() => {
    button('Close assistant').click()
  })
  await waitForUI(() => {
    expect(send.disabled).toBe(false)
  })
  const inputs = () => api.requestsTo('POST', `${agentPath}/inputs`)
  expect(inputs()).toHaveLength(0)
  expect(field.value).toBe('Explain this page')

  const action = document.createElement('button')
  action.textContent = 'Inspect current usage'
  action.getBoundingClientRect = () => new DOMRect(0, 0, 20, 20)
  dom.container.append(action)
  const modal = document.createElement('dialog')
  modal.setAttribute('aria-label', 'Later dialog')
  modal.getBoundingClientRect = () => action.getBoundingClientRect()
  act(() => {
    form.requestSubmit()
    modal.open = true
    dom.container.append(modal)
  })
  await waitForUI(() => {
    expect(inputs()).toHaveLength(1)
    expect(field.value).toBe('')
  })
  const [context] = schemas.zCreateAgentInputRequest.parse(inputs()[0]?.body).content_blocks
  if (context?.type !== 'text') throw new Error('Missing page context')
  expect(context.text).toMatch(/Inspect current usage[^\n]*\[e\d+\]/)
  expect(context.text).not.toContain('Later dialog')
})

it('keeps both drafts when the agent rejects an Overview question', async () => {
  const { api, membershipPath, button, status } = await mountPanel({
    overview: true,
    welcome: true,
    history: { inputKind: 'config_change', hasOlder: false },
  })
  const { field, form, send } = overviewPrompt()
  act(() => {
    field.focus()
  })
  await waitForUI(() => {
    expect(dom.container.querySelector('textarea')?.disabled).toBe(false)
  })
  expect(send.disabled).toBe(true)
  fill(field, '  ')
  expect(send.disabled).toBe(true)
  click(button('Build a Slack bot'))
  expect(send.disabled).toBe(false)
  fill(field, '')
  expect(send.disabled).toBe(true)
  fill(field, 'Overview question')
  expect(send.disabled).toBe(false)
  act(() => {
    pressShortcut()
  })
  const composer = dom.container.querySelector('textarea')
  if (!composer) throw new Error('Missing composer')
  fill(composer, 'Separate draft')
  click(button('Close assistant'))
  await waitForUI(() => {
    expect(send.disabled).toBe(false)
  })
  status.input = 409
  act(() => {
    form.requestSubmit()
  })
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Backlog full')
    expect(dom.container.querySelector<HTMLTextAreaElement>('dialog[open] textarea')?.value).toBe(
      'Separate draft',
    )
  })
  click(button('Close assistant'))
  await waitForUI(() => {
    expect(form.closest('[inert]')).toBeNull()
    expect(field.value).toBe('Overview question')
  })
  const dismissals = () => api.requestsTo('PATCH', membershipPath)
  expect(dismissals()).toHaveLength(0)
  status.input = 201
  act(() => {
    pressShortcut()
    composer.form?.requestSubmit()
  })
  await waitForUI(() => {
    expect(dismissals().map((request) => request.body)).toEqual([{ welcome_pending: false }])
  })
  await waitForUI(() => {
    expect(dom.container.textContent).not.toContain('What would you like to build?')
    expect(dom.container.querySelector('section h2')?.textContent).toBe('Usage')
    expect(dom.container.querySelector('dialog[open] [aria-label="Move assistant"]')).not.toBeNull()
  })
})

it('keeps the panel closed when a first send is accepted after Skip', async () => {
  const { api, button, delay, membershipPath } = await mountPanel({
    overview: true,
    welcome: true,
    history: { inputKind: 'config_change', hasOlder: false },
  })
  const { field, form, send } = overviewPrompt()
  const accepted = createControlledPromise<undefined>()
  delay.input = accepted
  fill(field, 'Help me build an agent')
  await waitForUI(() => {
    expect(send.disabled).toBe(false)
  })
  act(() => {
    form.requestSubmit()
  })
  click(button('Close assistant'))
  await waitForUI(() => {
    expect(form.closest('[inert]')).toBeNull()
  })
  click(button('Skip to dashboard'))
  await waitForUI(() => {
    expect(dom.container.textContent).not.toContain('Skip to dashboard')
  })
  accepted.resolve(undefined)
  await waitForUI(() => {
    expect(field.value).toBe('')
  })
  expect(dom.container.querySelector('dialog[open]')).toBeNull()
  expect(api.requestsTo('PATCH', membershipPath)).toHaveLength(1)
})

it('centers the same Overview prompt for a pending welcome and keeps its draft after Skip', async () => {
  const { api, agentPath, membershipPath, button, project, router, status, delay, refreshPanel } =
    await mountPanel({
      overview: true,
      welcome: true,
      history: { inputKind: 'config_change', hasOlder: false },
    })
  const welcome = () => dom.container.textContent.includes('What would you like to build?')
  const { field, form } = overviewPrompt()
  expect(welcome()).toBe(true)
  expect(dom.container.querySelectorAll('form')).toHaveLength(1)
  await act(() =>
    router.navigate({ to: '/projects/$projectId', params: { projectId: project.id } }),
  )
  expect(welcome()).toBe(false)
  await act(() => router.navigate({ to: '/' }))
  const draft = 'I want to build a Slack bot that answers my team’s questions.'
  click(button('Build a Slack bot'))
  expect(field.value).toBe(draft)
  expect(document.activeElement).toBe(field)
  expect(field.selectionStart).toBe(draft.length)
  expect(welcome()).toBe(true)
  status.dismiss = 503
  click(button('Skip to dashboard'))
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Couldn’t save your progress.')
  })
  expect(welcome()).toBe(true)
  status.dismiss = 200
  const saved = createControlledPromise<undefined>()
  delay.patch = saved
  click(button('Skip to dashboard'))
  await refreshPanel(503)
  saved.resolve(undefined)
  await waitForUI(() => {
    expect(welcome()).toBe(false)
  })
  expect(api.requestsTo('PATCH', membershipPath).at(-1)?.body).toEqual({ welcome_pending: false })
  expect(overviewPrompt().form).toBe(form)
  expect(field.value).toBe(draft)
  const inputs = () => api.requestsTo('POST', `${agentPath}/inputs`)
  expect(inputs()).toHaveLength(0)
  act(() => {
    form.requestSubmit()
  })
  await waitForUI(() => {
    expect(field.value).toBe('')
  })
  expect(inputs()).toHaveLength(1)
  expect(api.requestsTo('PATCH', membershipPath)).toHaveLength(2)
})

async function holdMembershipUpdate(
  panel: Awaited<ReturnType<typeof mountPanel>>,
  action = () => {
    panel.button('Skip to dashboard').click()
  },
) {
  const { api, delay, membershipPath } = panel
  const writes = () => api.requestsTo('PATCH', membershipPath)
  const previousWrites = writes().length
  const ack = createControlledPromise<undefined>()
  delay.patch = ack
  act(action)
  await waitForUI(() => {
    expect(writes()).toHaveLength(previousWrites + 1)
  })
  return async () => {
    const reads = () =>
      api.requestsTo('GET', membershipPath).length + api.requestsTo('GET', '/api/v1/me').length
    const previous = reads()
    delay.membership = createControlledPromise<undefined>()
    ack.resolve(undefined)
    await waitForUI(() => {
      expect(reads()).toBeGreaterThan(previous)
    })
    await act(() => new Promise<void>((resolve) => setTimeout(resolve, 0)))
  }
}

it.each(['redacted response', 'newer selection', 'newer denial'] as const)(
  'uses the latest membership observation after Skip with a %s',
  async (scenario) => {
    const panel = await mountPanel({ overview: true, welcome: true })
    panel.setConnected(scenario === 'newer denial')
    const release = await holdMembershipUpdate(panel)
    if (scenario === 'newer selection') {
      panel.setConnected(true)
      await panel.resetMembership()
      fill(overviewPrompt().field, 'My draft')
    } else if (scenario === 'newer denial') {
      await panel.refreshPanel(404)
    }
    await release()
    await waitForUI(() => {
      const current = dom.container.querySelector<HTMLInputElement>('input[name="message"]')
      expect(current?.value).toBe(scenario === 'newer selection' ? 'My draft' : undefined)
    })
  },
)

it.each(['before Skip', 'while Skip is in flight', 'after Create before Skip'] as const)(
  'protects the active draft when the account changes %s',
  async (when) => {
    const creating = when === 'after Create before Skip'
    const panel = await mountPanel({ overview: true, welcome: creating ? 'setup' : true })
    if (creating) {
      click(panel.button('Set up assistant'))
      await waitForUI(() => {
        expect(panel.button('Create assistant').disabled).toBe(false)
      })
      panel.delay.membership = createControlledPromise<undefined>()
      click(panel.button('Create assistant'))
      await waitForUI(() => {
        expect(panel.api.requestsTo('GET', panel.membershipPath)).toHaveLength(1)
        expect(dom.container.textContent).toContain('Finishing setup…')
      })
    } else fill(overviewPrompt().field, 'First account draft')
    const original = dom.container.querySelector<HTMLInputElement>('input[name="message"]')
    if (when !== 'while Skip is in flight') panel.signInElsewhere()
    const release = await holdMembershipUpdate(panel)
    if (when !== 'while Skip is in flight') {
      panel.switchOrg()
      fill(overviewPrompt().field, 'First account draft in another organization')
    } else {
      panel.signInElsewhere()
      await panel.refreshPanel(200, 'me')
      await waitForUI(() => {
        expect(overviewPrompt().field.value).toBe('')
      })
      fill(overviewPrompt().field, 'Second account draft')
    }
    panel.delay.me = createControlledPromise<undefined>()
    await release()
    await waitForUI(() => {
      expect(original?.isConnected).not.toBe(true)
      const field = dom.container.querySelector<HTMLInputElement>('input[name="message"]')
      expect(field?.checkVisibility() ? field.value : undefined).toBe(
        when === 'while Skip is in flight' ? 'Second account draft' : undefined,
      )
      expect(panel.api.requestsTo('GET', '/api/v1/me').length).toBeGreaterThan(0)
    })
  },
)

it('retires the previous assistant when a welcome response arrives before a new selection', async () => {
  const panel = await mountPanel({
    overview: true,
    welcome: true,
    history: { inputKind: 'config_change', hasOlder: false },
  })
  const { field, form, send } = overviewPrompt()
  fill(field, 'My first question')
  await waitForUI(() => {
    expect(send.disabled).toBe(false)
  })
  const welcome = await holdMembershipUpdate(panel, () => {
    form.requestSubmit()
  })
  click(panel.button('Assistant settings'))
  const alternative = () =>
    dom.container.querySelector<HTMLButtonElement>('[aria-label="Assistant history"] button')
  await waitForUI(() => {
    expect(alternative()?.textContent).toContain(panel.otherAgent.name)
  })
  const selection = await holdMembershipUpdate(panel, () => {
    alternative()?.click()
  })
  expect(panel.api.requestsTo('PATCH', panel.membershipPath).map(({ body }) => body)).toEqual([
    { welcome_pending: false },
    { assistant_agent_id: panel.otherAgent.id },
  ])
  await welcome()
  const previousComposer = dom.container.querySelector('textarea')
  expect(previousComposer?.isConnected).toBe(true)
  await selection()
  await waitForUI(() => {
    expect(previousComposer?.isConnected).toBe(false)
  })
})

it('keeps the Overview draft when a submit overlaps navigation and restores it on project Overview', async () => {
  const { api, agentPath, button, project, router } = await mountPanel({
    overview: true,
    history: { inputKind: 'config_change', hasOlder: false },
  })
  const { field, form, send } = overviewPrompt()
  fill(field, 'Show my usage')
  await waitForUI(() => {
    expect(send.disabled).toBe(false)
  })
  const routeReady = createControlledPromise<undefined>()
  router.routesByPath['/agents'].updateLoader({ loader: () => routeReady })
  await act(async () => {
    const navigation = router.navigate({ to: '/agents' })
    expect(router.state.status).toBe('pending')
    form.requestSubmit()
    routeReady.resolve(undefined)
    await navigation
  })
  expect(form.closest('[inert]')).not.toBeNull()
  expect(button('Assistant').inert).toBe(false)
  await act(() =>
    router.navigate({ to: '/projects/$projectId', params: { projectId: project.id } }),
  )
  expect(overviewPrompt().form.closest('[inert]')).toBeNull()
  expect(overviewPrompt().field.value).toBe('Show my usage')
  expect(api.requestsTo('POST', `${agentPath}/inputs`)).toHaveLength(0)
})

it('restores the saved window without stealing focus and returns focus to the header on reset', async () => {
  const { button } = await mountPanel({
    savedWindow: JSON.stringify({ open: true, position: null, size: { width: 360, height: 420 } }),
  })
  const dialog = dom.container.querySelector('dialog')
  expect(dialog?.open).toBe(true)
  expect(dialog?.style.height).toBe('420px')
  expect(document.activeElement).toBe(document.body)
  act(() => {
    button('Reset size and position').click()
  })
  expect(dialog?.style.height).toBe('')
  expect(document.activeElement).toBe(button('Move assistant'))
})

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
  const panel = await mountPanel()
  const { api, historyRequests, button, refreshPanel, open } = panel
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
  const release = await holdMembershipUpdate(panel, () => {
    button('Disconnect').click()
  })
  await refreshPanel(503)
  await release()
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
