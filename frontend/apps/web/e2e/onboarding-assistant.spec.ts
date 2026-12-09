import { schemas } from '@omnara/sdk'
import { expect, test } from '@playwright/test'

import { installFailureTracking, requiredEnvironmentVariable } from './fixtures'
import { signIn } from './helpers'

const onboardingEmail = requiredEnvironmentVariable('OMNARA_WEB_E2E_ONBOARDING_EMAIL')
test.use({ baseURL: requiredEnvironmentVariable('OMNARA_WEB_E2E_ONBOARDING_URL') })

test('sets up an assistant in an empty organization and uses it from the overview and its own event log', async ({
  page,
}) => {
  const failures = installFailureTracking(page)
  await signIn(page, onboardingEmail, '/')
  const setUp = page.getByRole('button', { name: 'Set up assistant', exact: true })
  const prompt = page.getByRole('textbox', { name: 'Ask Omnara assistant', exact: true })
  const agents = page.getByRole('heading', { name: 'Recent agents' })
  await expect(page.getByRole('heading', { name: 'Usage', exact: true })).toBeVisible()
  await expect(page.getByRole('slider', { name: / per day by / })).toBeVisible()
  await expect(agents).toBeVisible()

  const panel = page.getByRole('dialog', { name: 'Assistant', exact: true })
  const composer = panel.getByRole('textbox')
  await expect(setUp.or(prompt)).toBeVisible()
  await expect(page.locator('[data-floating-launcher]')).toBeHidden()
  if (await setUp.isVisible()) {
    await setUp.click()
    const create = page.getByRole('main').getByRole('button', { name: 'Create assistant' })
    await expect(create.or(prompt)).toBeVisible()
    await expect(panel).toBeHidden()
    if (await create.isVisible()) {
      await create.click()
      await expect(composer).toBeEditable()
      await panel.getByRole('button', { name: 'Close assistant' }).click()
      await expect(panel).toBeHidden()
    }
  }
  await expect(agents).toBeVisible()
  await expect(prompt).toBeEditable()

  const question = 'Open Members and show me how to invite someone.'
  const sent = page.waitForResponse(
    (response) =>
      response.request().method() === 'POST' &&
      /\/agents\/agt_[a-z2-7]+\/inputs$/.test(new URL(response.url()).pathname),
  )
  await prompt.fill(question)
  await expect(page.getByRole('button', { name: 'Send message', exact: true })).toBeEnabled()
  await prompt.press('Enter')
  const accepted = await sent
  expect(accepted.ok()).toBe(true)
  const { agent_input: input } = schemas.zCreateAgentInputResponse.parse(await accepted.json())
  const blocks = input.content_blocks ?? []
  expect(blocks.some((block) => block.type === 'text' && block.text === question)).toBe(true)
  const context = blocks.find(
    (block) => block.type === 'text' && block.metadata?.omnara_hidden === 'true',
  )
  if (context?.type !== 'text') throw new Error('Missing page context')
  expect(context.text).toContain('"route":"/"')
  expect(context.text).not.toContain(question)
  await expect(page).toHaveURL('/members')
  await expect(page.getByRole('status').filter({ hasText: 'Invite someone here.' })).toBeVisible()
  const invite = page.getByRole('button', { name: 'Invite user', exact: true })
  await expect(invite).toHaveAttribute('data-assistant-point', '')
  await expect(panel).toBeVisible()
  await expect(
    panel.getByText('Use the highlighted Invite user button.', { exact: true }),
  ).toBeVisible()
  await expect(panel.getByRole('button', { name: /pointed at "Invite user"/i })).toBeVisible()
  await expect(page.getByRole('dialog', { name: 'Invite members' })).toHaveCount(0)
  await expect(panel.getByText(question, { exact: true })).toBeVisible()
  await panel.getByRole('textbox').fill('Still thinking')
  await expect(invite).toHaveAttribute('data-assistant-point', '')
  await invite.press('Escape')
  await expect(invite).not.toHaveAttribute('data-assistant-point')
  await page.getByRole('link', { name: 'Overview', exact: true }).click()
  await expect(agents).toBeVisible()
  await expect(composer).toHaveValue('Still thinking')
  await expect(panel.getByText(question, { exact: true })).toBeVisible()
  await page.reload()
  await expect(agents).toBeVisible()
  await expect(panel.getByText(question, { exact: true })).toBeVisible()
  await composer.fill('Draft for the event log')
  await page
    .locator('section', { has: agents })
    .getByRole('link', { name: /^Omnara assistant/ })
    .click()
  await expect(page).toHaveURL((url) => url.pathname.endsWith(`/agents/${input.agent_id}/events`))
  const toolResults = page.getByRole('cell', { name: 'tool_result', exact: true })
  await expect(toolResults.first()).toBeVisible()
  const previousResults = await toolResults.count()
  const builder = page.getByRole('button', { name: 'Builder', exact: true })
  await expect(builder).toBeHidden()
  await expect(composer).toHaveValue('Draft for the event log')
  const config = page.getByRole('link', { name: 'Agent configuration', exact: true })
  const move = panel.getByRole('button', { name: 'Move assistant' })
  const dialogBox = await panel.boundingBox()
  const handle = await move.boundingBox()
  const configBox = await config.boundingBox()
  if (!dialogBox || !handle || !configBox) throw new Error('Assistant window is not visible')
  const grabToRightEdge = dialogBox.x + dialogBox.width - (handle.x + handle.width / 2)
  await move.dragTo(config, {
    force: true,
    targetPosition: { x: configBox.width * 0.6 - grabToRightEdge, y: 12 },
  })
  await expect
    .poll(() =>
      config.evaluate((link) => {
        const { left, top, width, height } = link.getBoundingClientRect()
        const at = (x: number) => document.elementFromPoint(x, top + height / 2)
        return (
          at(left + width / 2)?.closest('dialog') != null && link.contains(at(left + width - 2))
        )
      }),
    )
    .toBe(true)
  const pressedOnLink = config.evaluate(
    (link) =>
      new Promise<boolean>((resolve) => {
        link.addEventListener(
          'pointerdown',
          (event) => {
            if (!(event instanceof PointerEvent)) return
            resolve(link.contains(document.elementFromPoint(event.clientX, event.clientY)))
          },
          { once: true },
        )
      }),
  )
  await composer.fill('Point at Agent configuration, then click it and expand Built-in tools.')
  await composer.press('Enter')
  await expect(
    page.getByRole('status').filter({ hasText: 'Your agent settings are here.' }),
  ).toBeVisible()
  await expect(builder).toBeVisible()
  expect(await pressedOnLink).toBe(true)
  await expect(panel).toBeVisible()
  await expect(
    panel.getByText('Agent configuration and Built-in tools are open.', { exact: true }),
  ).toBeVisible()
  await panel.getByRole('button', { name: 'Close assistant' }).click()
  await expect(page.getByRole('textbox', { name: /^Instructions/ })).not.toBeEditable()
  await expect(page.getByRole('button', { name: 'Add tools' })).toBeDisabled()
  const builtInTools = page.getByRole('button', { name: 'Built-in tools', exact: true })
  const permission = page.getByRole('radiogroup', { name: 'storage_read permission' })
  await expect(builtInTools).toHaveAttribute('aria-expanded', 'true')
  await expect(permission).toBeVisible()
  await expect(permission.getByRole('radio', { checked: true })).toBeDisabled()
  await expect(page.getByRole('button', { name: 'Remove web_fetch' })).toBeDisabled()
  await builtInTools.press('Space')
  await expect(permission).toBeHidden()
  await expect(page.getByRole('button', { name: 'Add source' })).toBeEnabled()
  await expect(page.getByRole('button', { name: 'Add server' })).toBeEnabled()
  await expect(page.getByRole('button', { name: 'Save config' })).toBeVisible()
  await page.getByRole('main').getByRole('button', { name: 'Cancel editing' }).click()
  await expect(toolResults).toHaveCount(previousResults + 3)

  const callsURL = new URL('tool-calls', accepted.url()).href
  const calls = await page.evaluate(async (url) => (await fetch(url)).text(), callsURL)
  const acknowledged = schemas.zListToolCallsResponse
    .parse(JSON.parse(calls))
    .data.filter((call) => call.outcome === 'succeeded')
  const completedPosts = new Set(
    acknowledged.map((call) => `request: POST ${callsURL}/${call.id}/result (net::ERR_ABORTED)`),
  )
  expect(failures.filter((failure) => !completedPosts.has(failure))).toEqual([])
})
