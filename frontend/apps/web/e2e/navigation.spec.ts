import { expect, test } from '@playwright/test'

import {
  createProfile,
  installFailureTracking,
  requiredEnvironmentVariable,
  signIn,
  signInThroughLoginForm,
} from './helpers'

const projectID = requiredEnvironmentVariable('OMNARA_WEB_E2E_PROJECT_ID')
const orgName = requiredEnvironmentVariable('OMNARA_WEB_E2E_ORG_NAME')
const switchOrgName = requiredEnvironmentVariable('OMNARA_WEB_E2E_SWITCH_ORG_NAME')
const createdOrgName = 'zz web created organization'
const adminEmail = requiredEnvironmentVariable('OMNARA_WEB_E2E_ADMIN_EMAIL')
const inviteeEmail = requiredEnvironmentVariable('OMNARA_WEB_E2E_INVITEE_EMAIL')
const createAgentPath = `/projects/${projectID}/agents/new`

test('returns to a protected deep link after login', async ({ page }) => {
  const failures = installFailureTracking(page)
  await signInThroughLoginForm(page, adminEmail, `${createAgentPath}?source=e2e#yaml`)
  await expect(page.getByRole('button', { name: 'Create & launch agent' })).toBeVisible()
  expect(failures).toEqual([])
})

test('confirms Back before leaving an unsaved configuration of the same agent', async ({
  page,
}, info) => {
  await createProfile(page, `Agent history ${info.retry}`, 'Initial instructions.')
  await page.getByRole('button', { name: 'Launch', exact: true }).click()
  await page.getByRole('button', { name: 'Chat', exact: true }).click()
  await expect(page).toHaveURL(/\/chat$/)
  const chatUrl = page.url()
  await page.getByRole('button', { name: 'Event log', exact: true }).click()
  const open = page.getByRole('link', { name: 'Agent configuration', exact: true })
  await open.click()
  await expect(page).toHaveURL(/\/events\?config=true$/)
  const configUrl = page.url()
  const instructions = page.getByRole('textbox', { name: /^Instructions/ })
  await instructions.fill('Keep this draft.')
  await expect(page.getByRole('button', { name: 'Discard changes' })).toBeVisible()

  const messages: string[] = []
  let discard = false
  page.on('dialog', async (dialog) => {
    messages.push(dialog.message())
    if (discard) await dialog.accept()
    else await dialog.dismiss()
  })
  await page.evaluate(() => {
    window.history.back()
  })
  const warning = 'You have unsaved changes. Discard them?'
  await expect.poll(() => messages).toEqual([warning])
  await expect(page).toHaveURL(configUrl)
  await expect(instructions).toHaveValue('Keep this draft.')

  discard = true
  await page.evaluate(() => {
    window.history.back()
  })
  await expect(page).toHaveURL(chatUrl)
  await expect(instructions).toBeHidden()
  expect(messages).toEqual([warning, warning])

  await open.click()
  await instructions.fill('Saved instructions.')
  await page.getByRole('button', { name: 'Save config' }).click()
  await expect(page).toHaveURL(chatUrl)
  await expect(instructions).toBeHidden()
  expect(messages).toEqual([warning, warning])

  await open.click()
  await expect(instructions).toHaveValue('Saved instructions.')
  await instructions.fill('Discard this draft.')
  await page.getByRole('button', { name: 'Agent configuration', exact: true }).click()
  await expect(page).toHaveURL(chatUrl)
  expect(messages).toEqual([
    warning,
    warning,
    'You have unsaved configuration changes. Discard them?',
  ])
})

test('switches organizations from a project page', async ({ page }) => {
  const failures = installFailureTracking(page, [
    new RegExp(`^response: 404 /api/v1/orgs/[^/]+/projects/${projectID}$`),
  ])
  await signIn(page, adminEmail, `/projects/${projectID}/agents`)

  await page.getByRole('button', { name: orgName }).click()
  await page.getByRole('menuitem', { name: switchOrgName }).click()

  await expect(page).toHaveURL('/')
  await expect(page.getByRole('button', { name: switchOrgName })).toBeVisible()
  await expect(page.getByRole('heading', { name: 'Project not found' })).toHaveCount(0)

  const link = `/projects/${projectID}/agents?tab=instances#shared`
  await page.goto(link)
  await page.getByRole('button', { name: `Switch to ${orgName}` }).click()
  await expect(page.getByRole('heading', { name: 'Agent instances' })).toBeVisible()
  await expect(page).toHaveURL(link)
  expect(failures).toEqual([])
})

test('creates an organization from a project page', async ({ page }) => {
  const failures = installFailureTracking(page)
  await signIn(page, adminEmail, `/projects/${projectID}/agents`)

  await page.getByRole('button', { name: orgName }).click()
  await page.getByRole('menuitem', { name: 'New organization' }).click()
  await page.getByRole('textbox', { name: 'Name', exact: true }).fill(createdOrgName)
  await page.getByRole('button', { name: 'Create organization' }).click()

  await expect(page).toHaveURL('/')
  await expect(page.getByRole('button', { name: createdOrgName })).toBeVisible()
  await expect(page.getByRole('heading', { name: 'Project not found' })).toHaveCount(0)
  expect(failures).toEqual([])
})

test('opens and answers pending invitations outside onboarding', async ({ page }) => {
  const failures = installFailureTracking(page)
  await signIn(page, inviteeEmail, '/')

  const pendingInvitations = page.getByRole('link', {
    name: /^Pending invitations, [1-3]$/,
  })
  await expect(pendingInvitations).toBeVisible()
  await pendingInvitations.click()

  await expect(page).toHaveURL('/invitations')
  await expect(page.getByRole('heading', { name: 'Pending invitations' })).toBeVisible()

  const declineButtons = page.getByRole('button', { name: /^Decline invitation to / })
  await expect(declineButtons.first()).toBeVisible()
  const invitationCount = await declineButtons.count()
  expect(invitationCount).toBeGreaterThan(0)

  const invitationLabel = await declineButtons.first().getAttribute('aria-label')
  const invitationName = invitationLabel?.replace('Decline invitation to ', '').trim()
  if (!invitationName) throw new Error('Pending invitation organization name is missing')
  await declineButtons.first().click()

  await expect(
    page.getByRole('button', { name: `Decline invitation to ${invitationName}` }),
  ).toHaveCount(0)
  await expect(declineButtons).toHaveCount(invitationCount - 1)

  const acceptButton = page.getByRole('button', { name: /^Accept invitation to / }).first()
  const acceptLabel = await acceptButton.getAttribute('aria-label')
  const acceptedOrgName = acceptLabel?.replace('Accept invitation to ', '').trim()
  if (!acceptedOrgName) throw new Error('Accepted invitation organization name is missing')
  await acceptButton.click()

  await expect(page).toHaveURL('/')
  await expect(page.getByRole('button', { name: acceptedOrgName })).toBeVisible()
  await page.getByRole('button', { name: 'Skip to dashboard' }).click()
  await expect(page.getByRole('heading', { name: 'Recent agents' })).toBeVisible()
  await expect(page.getByRole('heading', { name: 'Usage', exact: true })).toBeVisible()
  await expect(page.getByRole('slider', { name: / per day by / })).toBeVisible()

  expect(failures).toEqual([])
})
