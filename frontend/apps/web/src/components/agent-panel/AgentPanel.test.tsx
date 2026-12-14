/** @vitest-environment happy-dom */

import { schemas } from '@omnara/sdk'
import { createControlledPromise } from '@tanstack/react-router'
import { act } from 'react'
import { expect, it, vi } from 'vitest'

import { waitForUI } from '@/test/secret-editor'

import { dom, mountPanel, nextUserID } from './agent-panel-test-fixture'
import { assistantShortcut } from './useAssistantShortcut'

function overviewPrompt() {
  const field = dom.container.querySelector<HTMLInputElement>('input[name="message"]')
  const send = field?.form?.querySelector<HTMLButtonElement>('button[type="submit"]')
  if (!field?.form || !send) throw new Error('Missing Overview assistant form')
  return { field, form: field.form, send }
}

function waitForEnabled(control: HTMLButtonElement | HTMLTextAreaElement | null) {
  return waitForUI(() => {
    expect(control?.disabled).toBe(false)
  })
}

function click(button: HTMLButtonElement) {
  act(() => {
    button.click()
  })
}

function submit(form: HTMLFormElement | null | undefined) {
  if (!form) throw new Error('Missing message form')
  act(() => {
    form.requestSubmit()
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
      history: 'initial',
    })
    await open()
    await waitForUI(() => {
      expect(button('What is Omnara?').disabled).toBe(false)
    })
    click(button('What is Omnara?'))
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
    click(button('Close assistant'))
    await waitForUI(() => {
      expect(button('Assistant').getAttribute('aria-expanded')).toBe('false')
      const cancels = api.requestsTo('POST', `${agentPath}/cancel`)
      expect(cancels.map((request) => request.body)).toEqual(
        denied == null ? [{ for_input_idempotency_key: key }] : [],
      )
    })
  },
)

it('rejects duplicate starter sends and keeps an independent draft on failure', async () => {
  const { open, button, api, agentPath, status } = await mountPanel({ history: 'initial' })
  status.input = 409
  await open()
  await waitForUI(() => {
    expect(button('What is Omnara?').disabled).toBe(false)
  })
  const composer = dom.container.querySelector('textarea')
  if (!composer) throw new Error('Missing composer')
  fill(composer, 'My draft')
  act(() => {
    button('What is Omnara?').click()
    composer.form?.requestSubmit()
  })
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Backlog full')
  })
  expect(composer.value).toBe('My draft')
  const inputs = api.requestsTo('POST', `${agentPath}/inputs`)
  expect(inputs).toHaveLength(1)
  expect(
    schemas.zCreateAgentInputRequest.parse(inputs[0]?.body).content_blocks.at(-1),
  ).toMatchObject({
    type: 'text',
    text: 'What is Omnara?',
  })
})

it('restores the Overview draft when the member can message the assistant again', async () => {
  const panel = await mountPanel({ overview: true, history: 'initial' })
  const { field, send } = overviewPrompt()
  fill(field, 'My question')
  await waitForEnabled(send)
  panel.project.access.can_operate = false
  await panel.refreshPanel(200, 'project')
  expect(field.disabled).toBe(true)
  expect(field.placeholder).toContain('read-only')
  expect(field.value).toBe('')
  expect(send.disabled).toBe(true)
  panel.project.access.can_operate = true
  await panel.expireProject()
  click(panel.button('Open chat'))
  await waitForEnabled(dom.container.querySelector('dialog[open] textarea'))
  click(panel.button('Close assistant'))
  await waitForEnabled(send)
  expect(field.value).toBe('My question')
  expect(panel.api.requestsTo('POST', `${panel.agentPath}/inputs`)).toHaveLength(0)
})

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

it('toggles chat from Overview with the keyboard into the composer and returns focus to the prompt', async () => {
  await mountPanel({
    overview: true,
    history: 'initial',
  })
  const { field } = overviewPrompt()
  act(() => {
    field.focus()
    pressShortcut()
  })
  const dialog = dom.container.querySelector('dialog')
  expect(dialog?.open).toBe(true)
  expect(overviewPrompt().form.closest('[inert]')).not.toBeNull()
  await waitForUI(() => {
    expect(document.activeElement).toBe(dialog?.querySelector('textarea'))
  })
  act(pressShortcut)
  await waitForUI(() => {
    expect(document.activeElement).toBe(field)
  })
})

it('sends only on a fresh submit after history recovers, using the page visible at that instant', async () => {
  const { api, agentPath, button, retry, status } = await mountPanel({
    overview: true,
    history: 'initial',
  })
  const { field, form, send } = overviewPrompt()
  status.history = 404
  fill(field, 'Explain this page')
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Conversation unavailable')
  })
  expect(send.disabled).toBe(true)
  submit(form)
  act(pressShortcut)
  status.history = 200
  retry()
  await waitForUI(() => {
    expect(dom.container.querySelector('textarea')?.disabled).toBe(false)
  })
  click(button('Close assistant'))
  await waitForEnabled(send)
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
    history: 'initial',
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
  act(pressShortcut)
  expect(dom.container.querySelector('section h2')?.textContent).toBe('Usage')
  const composer = dom.container.querySelector('textarea')
  if (!composer) throw new Error('Missing composer')
  fill(composer, 'Separate draft')
  click(button('Close assistant'))
  await waitForUI(() => {
    expect(dom.container.querySelector('section h2')).toBeNull()
    expect(send.disabled).toBe(false)
  })
  status.input = 409
  submit(form)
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

it('keeps the starter draft after skipping welcome without sending it', async () => {
  const { api, agentPath, membershipPath, button, status } = await mountPanel({
    overview: true,
    welcome: true,
  })
  const welcome = () => dom.container.textContent.includes('What would you like to build?')
  const { field } = overviewPrompt()
  const draft = 'I want to build a Slack bot that answers my team’s questions.'
  click(button('Build a Slack bot'))
  expect(field.value).toBe(draft)
  expect(document.activeElement).toBe(field)
  expect(welcome()).toBe(true)
  status.dismiss = 503
  click(button('Skip to dashboard'))
  await waitForUI(() => {
    expect(dom.container.textContent).toContain('Couldn’t save your progress.')
  })
  expect(welcome()).toBe(true)
  status.dismiss = 200
  click(button('Skip to dashboard'))
  await waitForUI(() => {
    expect(welcome()).toBe(false)
  })
  expect(api.requestsTo('PATCH', membershipPath).at(-1)?.body).toEqual({ welcome_pending: false })
  expect(field.value).toBe(draft)
  expect(api.requestsTo('POST', `${agentPath}/inputs`)).toHaveLength(0)
})

it.each(['redacted response', 'newer selection', 'newer denial'] as const)(
  'uses the latest membership observation after Skip with a %s',
  async (scenario) => {
    const panel = await mountPanel({ overview: true, welcome: true })
    panel.setConnected(scenario === 'newer denial')
    const release = await panel.holdMembershipUpdate()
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

it('keeps the new account’s selection and draft when the previous account’s Skip finishes', async () => {
  const panel = await mountPanel({ overview: true, welcome: true })
  fill(overviewPrompt().field, 'First account')
  panel.setConnected(false)
  const release = await panel.holdMembershipUpdate()
  panel.signInElsewhere()
  await panel.refreshPanel(200, 'me')
  await waitForUI(() => {
    expect(overviewPrompt().field.value).toBe('')
  })
  fill(overviewPrompt().field, 'Second account')
  const confirm = await release()
  expect(overviewPrompt().field.value).toBe('Second account')
  act(confirm)
  await waitForUI(() => {
    expect(panel.button('Skip to dashboard')).toBeDefined()
    expect(overviewPrompt().field.value).toBe('Second account')
  })
})

function existingAssistant() {
  return dom.container.querySelector<HTMLButtonElement>('[aria-label="Connect existing"] button')
}

it('withholds a disputed assistant and restores its drafts only after confirmation', async () => {
  const panel = await mountPanel({ overview: true, welcome: 'setup', history: 'initial' })
  click(panel.button('Set up assistant'))
  await waitForUI(() => {
    expect(existingAssistant()?.disabled).toBe(false)
  })
  const release = await panel.holdMembershipUpdate(() => existingAssistant()?.click())
  panel.setConnected(true)
  await panel.refreshPanel(200)
  fill(overviewPrompt().field, 'Overview draft')
  click(panel.button('Open chat'))
  const composer = () => dom.container.querySelector('textarea')
  await waitForUI(() => {
    expect(composer()?.disabled).toBe(false)
  })
  const field = composer()
  if (!field) throw new Error('Missing composer')
  fill(field, 'Chat draft')
  const file = new File(['note'], 'note.txt', { type: 'text/plain' })
  const paste = new Event('paste', { bubbles: true, cancelable: true })
  Object.defineProperty(paste, 'clipboardData', { value: { files: [file] } })
  act(() => {
    field.dispatchEvent(paste)
  })
  await waitForUI(() => {
    expect(panel.button('Remove note.txt').disabled).toBe(false)
  })
  const inputs = () => panel.api.requestsTo('POST', `${panel.agentPath}/inputs`)
  const response = createControlledPromise<undefined>()
  panel.delay.input = response
  panel.status.input = 503
  submit(composer()?.form)
  const confirm = await release()
  expect(composer()).toBeNull()
  expect(dom.container.querySelector('input[name="message"]')).toBeNull()
  act(confirm)
  await waitForUI(() => {
    expect(overviewPrompt().field.value).toBe('Overview draft')
    expect(composer()?.disabled).toBe(false)
  })
  expect(composer()?.readOnly).toBe(true)
  response.resolve(undefined)
  await vi.waitFor(
    async () => {
      await act(() => Promise.resolve())
      expect(composer()?.value).toBe('Chat draft')
    },
    { timeout: 2500 },
  )
  await panel.resetMembership()
  await waitForUI(() => {
    expect(composer()?.value).toBe('Chat draft')
    expect(panel.button('Remove note.txt').disabled).toBe(false)
  })
  panel.status.input = 201
  submit(composer()?.form)
  await waitForUI(() => {
    expect(inputs()).toHaveLength(2)
  })
  const [first, retry] = inputs()
  const blocks = schemas.zCreateAgentInputRequest.parse(first?.body).content_blocks
  expect(blocks.slice(-2)).toMatchObject([
    { type: 'text', text: 'Chat draft' },
    { type: 'media', filename: 'note.txt' },
  ])
  expect(retry?.headers.get('Idempotency-Key')).toBe(first?.headers.get('Idempotency-Key'))
  expect(retry?.body).toEqual(first?.body)
})

it('keeps the Overview draft when a submit overlaps navigation and restores it on project Overview', async () => {
  const { api, agentPath, button, project, router } = await mountPanel({
    overview: true,
    history: 'initial',
  })
  const { field, form, send } = overviewPrompt()
  fill(field, 'Show my usage')
  await waitForEnabled(send)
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

it.each([
  ['me', 'membership'],
  ['membership', 'me'],
] as const)(
  'gives the next user on this tab their own panel when the %s read shows the switch first',
  async (first, other) => {
    const { org, status, signInElsewhere, refreshPanel, retry } = await mountPanel({
      history: 'initial',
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
  },
)

it('honors disconnect even when revalidation fails', async () => {
  const panel = await mountPanel()
  const { historyRequests, button, refreshPanel, open } = panel
  await open()
  await waitForUI(() => {
    expect(historyRequests()).toHaveLength(1)
  })
  expect(historyRequests()[0]?.signal.aborted).toBe(false)
  click(button('Assistant settings'))
  await act(() => vi.dynamicImportSettled())
  await waitForUI(() => {
    expect(button('Disconnect')).toBeDefined()
  })
  await refreshPanel(503)
  const release = await panel.holdMembershipUpdate(() => {
    button('Disconnect').click()
  })
  await refreshPanel(503)
  await release()
  await waitForUI(() => {
    expect(historyRequests()[0]?.signal.aborted).toBe(true)
  })
})
