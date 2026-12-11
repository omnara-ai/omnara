import { schemas } from '@omnara/sdk'
import { type BrowserContext, expect, type Page } from '@playwright/test'

import {
  expectClearOfAssistantLauncher,
  expectIntegrationCapabilities,
  expectSlackAuthorization,
  installIntegrationFailureTracking,
  integrationCreation,
  mockSlackSetupReturn,
  openIntegrationSetup,
  readIntegration,
} from './fixtures'

export async function exerciseSlackIntegrationSetup(
  page: Page,
  context: BrowserContext,
  projectID: string,
  integrationName: string,
  profileId: string,
  profileName: string,
) {
  const failures = installIntegrationFailureTracking(page)
  await openIntegrationSetup(page, projectID, 'slack_thread', integrationName)
  const browserOrigin = new URL(page.url()).origin
  await page.getByLabel('Name in Slack', { exact: true }).fill('Engineering helper')
  await page.getByLabel('App configuration token', { exact: true }).fill('local-config-token')
  const connect = page.getByRole('button', { name: 'Create and connect', exact: true })
  await expect(connect).toBeEnabled()
  for (const height of [256, 512]) {
    const image = await page.evaluate((height) => {
      const canvas = document.createElement('canvas')
      canvas.width = 512
      canvas.height = height
      return canvas.toDataURL('image/png').slice('data:image/png;base64,'.length)
    }, height)
    await page.locator('#slack-app-icon').setInputFiles({
      name: 'icon.png',
      mimeType: 'image/png',
      buffer: Buffer.from(image, 'base64'),
    })
    if (height === 256) {
      await expect(page.getByRole('alert')).toContainText('App icon must be square')
      await expect(page.getByRole('button', { name: 'Remove', exact: true })).toHaveCount(0)
      await expect(page.getByText('icon.png', { exact: true })).toHaveCount(0)
      await expect(connect).toBeEnabled()
    } else {
      await expect(page.getByText('icon.png', { exact: true })).toBeVisible()
      await expect(page.getByRole('alert')).toHaveCount(0)
      await expect(connect).toBeEnabled()
      await page.getByRole('button', { name: 'Remove', exact: true }).click()
      await expect(page.getByText('icon.png', { exact: true })).toHaveCount(0)
    }
  }
  await page.getByRole('button', { name: 'Enter app details', exact: true }).click()
  await page.getByLabel('Client ID', { exact: true }).fill('local-slack-client')
  await page.getByLabel('Client secret', { exact: true }).fill('local-slack-secret')
  await page.getByLabel('Signing secret', { exact: true }).fill('local-slack-signing')
  await context.route('https://slack.com/**', async (route) => {
    await route.fulfill({
      contentType: 'text/html',
      body: '<p>Provider authorization boundary</p>',
    })
  })
  const pending = page.waitForResponse(
    (response) =>
      new URL(response.url()).pathname.endsWith('/oauth/setup') &&
      response.request().method() === 'POST',
  )
  const created = integrationCreation(page)
  await expectClearOfAssistantLauncher(page, connect, [390, 768])
  await connect.click()
  const creation = await created
  expect(creation.status()).toBe(201)
  expect(creation.request().postDataJSON()).toMatchObject({
    settings: { allow_external_users: true },
  })
  const integration = schemas.zIntegration.parse(await creation.json())
  const apiProjectPath = creation.url().replace(/\/integrations$/, '')
  const integrationPath = `/projects/${projectID}/integrations/${integration.id}`
  const response = await pending
  expect(response.status()).toBe(201)
  const setup = schemas.zIntegrationOAuthSetup.parse(await response.json())
  expect(setup.integration_id).toBe(integration.id)
  expect(response.request().postDataJSON()).toMatchObject({
    client_id: 'local-slack-client',
    return_to: integrationPath,
  })
  expect(response.request().postDataJSON()).not.toHaveProperty('provider')
  expectSlackAuthorization(setup.oauth_url, browserOrigin)
  const tabs = context.pages().length
  await page.getByRole('link', { name: 'Authorize in Slack' }).click()
  await expect(page.getByText('Provider authorization boundary')).toBeVisible()
  expect(context.pages()).toHaveLength(tabs)

  const projectPath = new URL(apiProjectPath).pathname
  const fixture = await mockSlackSetupReturn(page, projectPath, integration, setup.flow_id)
  fixture.complete()
  await page.goto(
    `${browserOrigin}${integrationPath}?integration_oauth=success&integration_id=${integration.id}`,
  )
  const mentions = page.getByRole('region', { name: 'Mentions', exact: true })
  await expect(
    mentions.getByRole('combobox', { name: 'Profiles for mentions', exact: true }),
  ).toBeVisible()
  await expect(page).toHaveURL(integrationPath)
  await expect(
    page.getByLabel('breadcrumb').getByText(integration.name, { exact: true }),
  ).toBeVisible()
  await expect(page.getByRole('dialog')).toHaveCount(0)
  await expect(mentions.getByLabel('Integration name', { exact: true })).toHaveCount(0)
  const external = mentions.getByRole('checkbox', { name: 'Allow external users' })
  await expect(external).toBeChecked()
  const save = mentions.getByRole('button', { name: 'Save changes', exact: true })
  await expect(save).toBeDisabled()
  await external.uncheck()
  await mentions
    .getByRole('combobox', { name: 'Profiles for mentions', exact: true })
    .fill(profileName)
  await page.getByRole('option', { name: profileName, exact: true }).click()
  // Close the profile picker so the selection settles before saving.
  await page.keyboard.press('Escape')
  await expect(
    mentions.getByRole('button', { name: `Remove ${profileName}`, exact: true }),
  ).toBeVisible()
  await expect(save).toBeEnabled()
  const savedSettings = page.waitForResponse(
    (result) =>
      result.request().method() === 'PUT' &&
      new URL(result.url()).pathname === `${projectPath}/integrations/${integration.id}`,
  )
  await expectClearOfAssistantLauncher(page, save, [390, 768])
  await save.click()
  const saved = await savedSettings
  expect(saved.status()).toBe(200)
  expect(saved.request().postDataJSON()).toEqual({
    settings: { allow_external_users: false, launcher: { profiles: [profileId] } },
  })
  const connected = schemas.zIntegration.parse(await saved.json())
  expect(connected).toMatchObject({
    id: integration.id,
    state: 'active',
    last_oauth_flow_id: setup.flow_id,
  })
  expect(connected.settings.launcher).toEqual({ profiles: [profileId] })
  expect(connected.settings.allow_external_users).toBe(false)
  await expect(save).toBeDisabled()
  await expectIntegrationCapabilities(page, connected)
  await expect(page.getByRole('heading', { name: integration.name, exact: true })).toBeVisible()
  await page.goto(
    `${browserOrigin}${integrationPath}?integration_oauth=success&integration_id=${integration.id}`,
  )
  await expect(page.getByRole('status').filter({ hasText: 'Account connected.' })).toBeVisible()
  await expect(
    mentions.getByRole('combobox', { name: 'Profiles for mentions', exact: true }),
  ).toBeVisible()
  await expect(
    mentions.getByRole('button', { name: `Remove ${profileName}`, exact: true }),
  ).toBeVisible()
  await expect(save).toBeDisabled()
  await expect(external).not.toBeChecked()
  expect((await readIntegration(page, apiProjectPath, integration.id)).settings.launcher).toEqual({
    profiles: [profileId],
  })
  await expect(page.getByRole('dialog')).toHaveCount(0)
  await expect(page).toHaveURL(integrationPath)
  await expect(page.getByRole('heading', { name: integration.name, exact: true })).toBeVisible()
  expect(failures).toEqual([])
}
