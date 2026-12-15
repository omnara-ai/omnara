import { schemas } from '@omnara/sdk'
import { expect, type Locator, type Page, type Request, test } from '@playwright/test'

import { installFailureTracking, requiredEnvironmentVariable, signIn } from './helpers'
import { fetchLocalAPI } from './transport'

const desktop = { width: 1280, height: 720 }
const mobile = { width: 390, height: 844 }

async function box(locator: Locator) {
  const rect = await locator.boundingBox()
  if (!rect) throw new Error('Element is not rendered')
  return rect
}

function expectNear(actual: number, expected: number) {
  expect(Math.abs(actual - expected)).toBeLessThan(1)
}

async function drag(page: Page, x: number, y: number, dx: number, dy: number) {
  await page.mouse.move(x, y)
  await page.mouse.down()
  await page.mouse.move(x + dx, y + dy, { steps: 4 })
  await page.mouse.up()
}

async function expectDocked(
  panel: Locator,
  button: { x: number; y: number; width: number },
  size: { width: number; height: number },
) {
  await expect(async () => {
    const window = await box(panel)
    expectNear(window.x + window.width, button.x + button.width)
    expectNear(window.y + window.height, button.y - 12)
    expectNear(window.width, size.width)
    expectNear(window.height, size.height)
  }).toPass()
}

async function archivePreviousAssistant(page: Page, orgID: string) {
  const membershipURL = new URL(`/api/v1/orgs/${orgID}/members/me`, page.url()).href
  const { assistant } = schemas.zGetCurrentOrgMembershipResponse.parse(
    await (await fetchLocalAPI(page, membershipURL)).json(),
  )
  if (!assistant) return
  const cookies = await page.context().cookies(membershipURL)
  const csrf =
    cookies.find((cookie) => cookie.name === '__Host-omnara_csrf') ??
    cookies.find((cookie) => cookie.name === 'omnara_csrf')
  if (!csrf) throw new Error('Missing CSRF cookie')
  const archiveURL = new URL(
    `/api/v1/orgs/${orgID}/projects/${assistant.project_id}/agents/${assistant.agent_id}/archive`,
    page.url(),
  )
  const response = await fetchLocalAPI(page, archiveURL.href, {
    method: 'POST',
    headers: { 'X-Omnara-CSRF': csrf.value, Origin: archiveURL.origin },
  })
  expect(response.ok()).toBe(true)
  await page.reload()
}

test('creates an assistant, isolates it across organizations, and restores it on return', async ({
  page,
}) => {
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
  await archivePreviousAssistant(page, org.id)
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
  await expect(page.getByRole('button', { name: 'Skip to dashboard' })).toBeVisible()
  await expect(panel).toBeHidden()
  const main = page.getByRole('main')
  await main.getByRole('button', { name: 'Set up assistant', exact: true }).click()
  await expect(main.getByText('You need a project where you can launch agents.')).toBeVisible()
  await expect(panel).toBeHidden()
  await expect(page.locator('[data-floating-launcher]')).toBeHidden()
  await expect.poll(() => streams.size).toBe(0)
  await page.getByRole('button', { name: otherOrg }).click()
  await page.getByRole('menuitem', { name: orgName, exact: true }).click()
  await page.goto(`/projects/${projectID}/agents`)
  await expect(panel.getByText(question, { exact: true })).toBeVisible()
  await expect(composer).toHaveValue('')
  await panel.getByRole('button', { name: 'Resize assistant' }).press('Escape')
  await expect(page.getByRole('button', { name: 'Assistant', exact: true })).toBeFocused()
  await expect.poll(() => streams.size).toBe(0)
  await page.reload()
  const launcher = page.getByRole('button', { name: 'Assistant', exact: true })
  await expect(launcher).toHaveAttribute('aria-expanded', 'false')
  const home = await box(launcher)
  await launcher.click()
  await expect(page.locator('[data-floating-launcher]')).toBeHidden()
  await expect(panel.getByText(question, { exact: true })).toBeVisible()
  const reset = panel.getByRole('button', { name: 'Reset size and position' })
  const move = panel.getByRole('button', { name: 'Move assistant' })
  await move.click({ trial: true })
  const docked = await box(panel)
  await drag(page, docked.x + 8, docked.y + 8, -40, -24)
  await expectDocked(panel, home, { width: docked.width + 40, height: docked.height + 24 })
  await expect(reset).toBeVisible()
  const handle = await box(move)
  await drag(page, handle.x + handle.width / 2, handle.y + handle.height / 2, -200, -40)
  const placed = await box(panel)
  expect(placed.x).toBeLessThan(docked.x - 40)
  await page.setViewportSize(mobile)
  await page.reload()
  await expect(panel).toBeInViewport({ ratio: 1 })
  await expect(composer).toBeInViewport()
  await page.setViewportSize(desktop)
  const restored = await box(panel)
  for (const side of ['x', 'y', 'width', 'height'] as const)
    expectNear(restored[side], placed[side])
  await move.dblclick()
  await expect(move).toBeFocused()
  await expect(panel).toBeVisible()
  await expect(reset).toHaveCount(0)
  await expectDocked(panel, home, docked)
  await panel.getByRole('button', { name: 'Close assistant' }).click()
  await page.setViewportSize(mobile)
  await page.goto(`/projects/${projectID}/agents/new`)
  const submit = page.getByRole('button', { name: 'Create & launch agent' })
  await submit.scrollIntoViewIfNeeded()
  await expect(launcher).toBeInViewport()
  await expect(submit).toBeInViewport({ ratio: 1 })
  const actions = await box(page.locator('.pinned-actions').filter({ has: submit }))
  const orb = await box(launcher)
  expect(orb.y + orb.height).toBeLessThanOrEqual(actions.y)
  await page.setViewportSize(desktop)
  for (const path of ['/user/account', '/device']) {
    await page.goto(path)
    await expect(page.getByRole('button', { name: 'Assistant', exact: true })).toHaveCount(0)
  }
  expect(failures).toEqual([])
})
