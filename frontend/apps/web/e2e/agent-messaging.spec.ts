import { expect, test } from '@playwright/test'

import { createProfile, installFailureTracking } from './helpers'

test('grants messaging to agents from a profile in the Builder', async ({ page }, info) => {
  // Reloading the editor may cancel its in-flight tool preview.
  const failures = installFailureTracking(page, [
    /^request: POST .*\/agent-configs\/tools \(net::ERR_ABORTED\)$/,
  ])
  const name = `Messaging recipients ${info.retry}`
  await createProfile(page, name, 'Review incoming requests.')
  await createProfile(page, `Messaging sender ${info.retry}`, 'Coordinate the reviewers.')

  const add = page.getByRole('button', { name: 'Add agent connection' })
  await add.click()
  await page.getByRole('menuitem', { name: 'Agents from a profile…' }).click()
  const search = page.getByRole('combobox', { name: 'Search profiles…' })
  await expect(search).toBeFocused()
  await search.fill(name)
  await page.getByRole('option').filter({ hasText: name }).click()
  await expect(add).toBeFocused()
  await page.getByRole('button', { name: 'Save revision' }).click()
  await expect(page.getByText('Version 2', { exact: true })).toBeVisible()

  await page.reload()
  const recipient = page.getByRole('button', { name: `Remove profile ${name}` })
  await expect(recipient).toBeVisible()
  await page.getByRole('button', { name: 'YAML' }).click()
  await expect(page.locator('.monaco-editor')).toContainText('agent_profile_ids:')
  await page.getByRole('button', { name: 'Builder', exact: true }).click()
  await recipient.click()
  await expect(recipient).toHaveCount(0)
  await expect(page.getByRole('button', { name: 'Save revision' })).toBeEnabled()
  expect(failures).toEqual([])
})
