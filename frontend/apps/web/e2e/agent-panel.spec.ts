import { schemas } from '@omnara/sdk'
import { expect, type Locator, type Page, type Request, test } from '@playwright/test'

import {
  expectClearOfAssistantLauncher,
  installFailureTracking,
  requiredEnvironmentVariable,
  signIn,
} from './helpers'
import { fetchLocalAPI } from './transport'

const desktop = { width: 1280, height: 720 }
const mobile = { width: 390, height: 844 }

async function box(locator: Locator) {
  const rect = await locator.boundingBox()
  if (!rect) throw new Error('Element is not rendered')
  return rect
}

async function expectFloatingLauncher(page: Page, action: Locator) {
  for (const viewport of [desktop, mobile]) {
    await page.setViewportSize(viewport)
    await expectClearOfAssistantLauncher(page, action)
    const shell = await box(page.locator('[data-slot="sidebar-inset"]'))
    const launcher = await box(page.getByRole('button', { name: 'Assistant', exact: true }))
    expect(shell.height).toBe(viewport.height)
    expect(launcher.width).toBeLessThanOrEqual(48)
    expect(viewport.width - launcher.x - launcher.width).toBeLessThanOrEqual(24)
  }
  await page.setViewportSize(desktop)
}

async function disconnectAssistant(page: Page, orgID: string) {
  const membershipURL = new URL(`/api/v1/orgs/${orgID}/members/me`, page.url()).href
  const cookies = await page.context().cookies(membershipURL)
  const csrf =
    cookies.find((cookie) => cookie.name === '__Host-omnara_csrf') ??
    cookies.find((cookie) => cookie.name === 'omnara_csrf')
  if (!csrf) throw new Error('Missing CSRF cookie')
  const reset = await fetchLocalAPI(page, membershipURL, {
    method: 'PATCH',
    headers: { 'X-Omnara-CSRF': csrf.value, Origin: new URL(membershipURL).origin },
    data: { assistant_agent_id: null },
  })
  expect(reset.ok()).toBe(true)
  expect(schemas.zUpdateCurrentOrgMembershipResponse.parse(await reset.json())).toMatchObject({
    org_id: orgID,
    assistant: null,
  })
}

test('creates an assistant, isolates it across organizations, and restores the saved selection on return', async ({
  page,
}, testInfo) => {
  const failures = installFailureTracking(page)
  let createRequests = 0
  const streams = new Set<Request>()
  page.on('request', (request) => {
    if (request.method() === 'POST' && request.url().endsWith('/assistant-agents')) createRequests++
    if (request.url().includes('/events/stream')) streams.add(request)
  })
  page.on('requestfailed', (request) => streams.delete(request))
  page.on('requestfinished', (request) => streams.delete(request))
  const email = requiredEnvironmentVariable('OMNARA_WEB_E2E_PANEL_EMAIL')
  const orgName = requiredEnvironmentVariable('OMNARA_WEB_E2E_ORG_NAME')
  const otherOrg = requiredEnvironmentVariable('OMNARA_WEB_E2E_SWITCH_ORG_NAME')
  const projectID = requiredEnvironmentVariable('OMNARA_WEB_E2E_PROJECT_ID')
  await signIn(page, email, `/projects/${projectID}/agents`)
  const me = schemas.zGetCurrentUserResponse.parse(
    await (await fetchLocalAPI(page, new URL('/api/v1/me', page.url()).href)).json(),
  )
  const org = me.orgs.find((item) => item.name === orgName)
  if (!org) throw new Error('Missing test organization')
  await disconnectAssistant(page, org.id)
  await page.reload()
  await page.getByRole('button', { name: 'Assistant', exact: true }).click()
  const panel = page.getByRole('dialog', { name: 'Assistant', exact: true })
  await expect(
    panel.getByRole('heading', { name: 'Set up your assistant', exact: true }),
  ).toBeVisible()
  await expect(panel.getByRole('button', { name: 'Create assistant', exact: true })).toBeEnabled()
  const membershipURL = new URL(`/api/v1/orgs/${org.id}/members/me`, page.url())
  await page.route(membershipURL.href, (route) =>
    route.fulfill({ status: 503, json: { code: 'service_unavailable', message: 'Unavailable' } }),
  )
  const creation = page.waitForResponse(
    (response) =>
      response.request().method() === 'POST' && response.url().endsWith('/assistant-agents'),
  )
  await panel.getByRole('button', { name: 'Create assistant', exact: true }).dblclick()
  const created = schemas.zCreateAssistantAgentResponse.parse(await (await creation).json())
  await expect(panel.getByRole('button', { name: 'Try again' })).toBeVisible()
  await panel.getByRole('button', { name: 'Close assistant' }).click()
  await page.getByRole('button', { name: 'Assistant', exact: true }).click()
  await expect(panel.getByRole('button', { name: 'Create assistant' })).toHaveCount(0)
  await expect(panel.getByRole('button', { name: 'Try again' })).toBeVisible()
  expect(new Set(failures.splice(0))).toEqual(new Set([`response: 503 ${membershipURL.pathname}`]))
  await page.unroute(membershipURL.href)
  await panel.getByRole('button', { name: 'Try again' }).click()
  await expect(panel.getByText('Omnara assistant', { exact: true })).toBeVisible()
  expect(createRequests).toBe(1)
  await expect(panel.getByText('How can I help?', { exact: true })).toBeVisible()
  await expect(
    panel.getByRole('button', { name: 'Help me build an agent', exact: true }),
  ).toBeVisible()
  const composer = panel.getByRole('textbox')
  await expect(composer).toBeEnabled()
  await expect.poll(() => streams.size).toBe(1)
  async function send(text: string) {
    await composer.fill(text)
    const sent = page.waitForResponse(
      (response) =>
        response.request().method() === 'POST' &&
        response.url().endsWith(`/agents/${created.agent_id}/inputs`),
    )
    await composer.press('Enter')
    return schemas.zCreateAgentInputResponse.parse(await (await sent).json()).agent_input
  }

  const pending = await send('Show me how to get started.')
  const stopped = page.waitForResponse(
    (response) =>
      response.request().method() === 'POST' &&
      response.url().endsWith(`/agents/${created.agent_id}/cancel`),
  )
  await panel.getByRole('button', { name: 'Close assistant' }).click()
  const canceled = await stopped
  expect(canceled.request().postDataJSON()).toEqual({
    for_input_idempotency_key: pending.input_idempotency_key,
  })
  expect(schemas.zCancelAgentResponse.parse(await canceled.json()).affected).toBe(true)
  await page.getByRole('button', { name: 'Assistant', exact: true }).click()

  const question = 'Which models can this project use?'
  const input = await send(question)
  const context = input.content_blocks?.find(
    (block) => block.type === 'text' && block.metadata?.omnara_hidden === 'true',
  )
  if (context?.type !== 'text') throw new Error('Missing page context')
  expect(context.text).toContain(org.id)
  expect(context.text).toContain(created.agent_id)
  await expect(panel).not.toContainText('Dashboard page context')
  await composer.fill('Private draft in the original org')
  await page.getByRole('button', { name: orgName }).click()
  await page.getByRole('menuitem', { name: otherOrg, exact: true }).click()
  await expect(page.getByRole('heading', { name: 'Recent agents' })).toBeVisible()
  await expect(page.getByRole('tablist', { name: 'Example' })).toBeVisible()
  await expect(panel).toBeHidden()
  await page.getByRole('button', { name: 'Assistant', exact: true }).click()
  await expect(panel.getByRole('heading', { name: 'Set up your assistant' })).toBeVisible()
  await expect(panel.getByRole('textbox')).toHaveCount(0)
  await panel.getByRole('button', { name: 'Close assistant' }).click()
  await expect.poll(() => streams.size).toBe(0)
  await page.getByRole('button', { name: otherOrg }).click()
  await page.getByRole('menuitem', { name: orgName, exact: true }).click()
  await page.goto(`/projects/${projectID}/agents`)
  await page.getByRole('button', { name: 'Assistant', exact: true }).click()
  await expect(panel.getByText(question, { exact: true })).toBeVisible()
  await expect(composer).toHaveValue('')
  await panel.getByRole('button', { name: 'Resize assistant' }).press('Escape')
  await expect(page.getByRole('button', { name: 'Assistant', exact: true })).toBeFocused()
  await expect.poll(() => streams.size).toBe(0)
  await page.reload()
  await expect(panel).toBeHidden()
  await page.getByRole('button', { name: 'Assistant', exact: true }).click()
  await expect(panel.getByText(question, { exact: true })).toBeVisible()
  await page.screenshot({ path: testInfo.outputPath('assistant-desktop.png') })
  const before = await box(panel)
  const viewport = page.locator('body')
  await panel.getByRole('button', { name: 'Move assistant' }).dragTo(viewport, {
    targetPosition: { x: before.x - 120, y: before.y + 24 },
  })
  const moved = await box(panel)
  expect(moved.x).toBeLessThan(before.x - 100)
  expect(moved.width).toBeCloseTo(before.width, 0)
  await panel.getByRole('button', { name: 'Resize assistant' }).dragTo(viewport, {
    targetPosition: { x: moved.x + 80, y: moved.y + 64 },
  })
  const resized = await box(panel)
  expect(resized.width).toBeLessThan(moved.width - 40)
  expect(resized.height).toBeLessThan(moved.height - 24)
  await page.setViewportSize(mobile)
  await expect(panel).toBeInViewport({ ratio: 1 })
  await expect(composer).toBeInViewport()
  await page.screenshot({ path: testInfo.outputPath('assistant-mobile.png') })
  await page.setViewportSize(desktop)
  await panel.getByRole('button', { name: 'Open agent', exact: true }).click()
  await expect(page).toHaveURL(`/projects/${projectID}/agents/${created.agent_id}/chat`)
  await expect(page.getByRole('button', { name: orgName })).toBeVisible()
  await expectFloatingLauncher(page, page.getByRole('button', { name: 'Send message' }))
  await page.goto(`/projects/${projectID}/agents/new`)
  await expectFloatingLauncher(page, page.getByRole('button', { name: 'Create & launch agent' }))
  await page.setViewportSize({ width: desktop.width, height: 360 })
  await page.goto(`/projects/${projectID}/agents/${created.agent_id}/events`)
  const addSchedule = page
    .locator('[data-slot="sidebar-group"]')
    .filter({ has: page.getByText('Schedules', { exact: true }) })
    .getByRole('button', { name: 'Add', exact: true })
  await expectClearOfAssistantLauncher(page, addSchedule, [768, desktop.width])
  await page.setViewportSize(desktop)
  for (const path of ['/user/account', '/device']) {
    await page.goto(path)
    await expect(page.getByRole('button', { name: 'Assistant', exact: true })).toHaveCount(0)
  }
  await disconnectAssistant(page, org.id)
  expect(failures).toEqual([])
})
