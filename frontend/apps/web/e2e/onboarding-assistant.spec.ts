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
  const assistant = page.getByRole('region', { name: 'Assistant', exact: true })
  const launcher = page.getByRole('button', { name: 'Assistant', exact: true })
  const create = assistant.getByRole('button', { name: 'Create assistant', exact: true })
  const welcome = assistant.getByText('How can I help?', { exact: true })
  await expect(create.or(welcome)).toBeVisible()
  if (await create.isVisible()) await create.click()
  await expect(welcome).toBeVisible()
  await expect(launcher).toHaveCount(0)
  await expect(assistant.getByRole('link', { name: 'Codex', exact: true })).toHaveAttribute(
    'href',
    /^codex:/,
  )

  const question = 'Open Members and show me how to invite someone.'
  const sent = page.waitForResponse(
    (response) =>
      response.request().method() === 'POST' &&
      /\/agents\/agt_[a-z2-7]+\/inputs$/.test(new URL(response.url()).pathname),
  )
  const composer = assistant.getByRole('textbox')
  await composer.fill(question)
  await composer.press('Enter')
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
  const panel = page.getByRole('dialog', { name: 'Assistant', exact: true })
  if (!(await panel.isVisible())) await launcher.click()
  await expect(
    panel.getByText('Use the highlighted Invite user button.', { exact: true }),
  ).toBeVisible()
  await expect(panel.getByRole('button', { name: /pointed at "Invite user"/i })).toBeVisible()
  await expect(page.getByRole('dialog', { name: 'Invite members' })).toHaveCount(0)
  await expect(panel.getByText(question, { exact: true })).toBeVisible()
  await panel.getByRole('textbox').fill('Still thinking')
  await page.getByRole('link', { name: 'Overview', exact: true }).click()
  await expect(assistant.getByRole('textbox')).toHaveValue('Still thinking')

  await assistant.getByRole('button', { name: 'Open agent' }).click()
  await page.getByRole('button', { name: 'Event log', exact: true }).click()
  await expect(page).toHaveURL((url) => url.pathname.endsWith(`/agents/${input.agent_id}/events`))
  const toolResults = page.getByRole('cell', { name: 'tool_result', exact: true })
  await expect(toolResults.first()).toBeVisible()
  const previousResults = await toolResults.count()
  const builder = page.getByRole('button', { name: 'Builder', exact: true })
  await expect(builder).toBeHidden()
  await launcher.click()
  const floatingComposer = panel.getByRole('textbox')
  await floatingComposer.fill(
    'Point at Agent configuration, then click it and expand Built-in tools.',
  )
  await floatingComposer.press('Enter')
  await expect(
    page.getByRole('status').filter({ hasText: 'Your agent settings are here.' }),
  ).toBeVisible()
  await expect(builder).toBeVisible()
  if (!(await panel.isVisible())) await launcher.click()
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
  await expect(page.getByRole('button', { name: 'Save model' })).toBeVisible()
  await page.getByRole('main').getByRole('button', { name: 'Close', exact: true }).click()
  await expect(toolResults).toHaveCount(previousResults + 3)

  expect(failures).toEqual([])
})
