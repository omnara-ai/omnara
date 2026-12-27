import { expect, type Page, test } from '@playwright/test'

const token = 'fixture_token-01'
const password = 'Correct Horse Battery 1!'
const device = '/device?user_code=ABCDE-F1234'
const oauth = '/oauth/authorize?client_id=demo&state=abc%2B123&scope=openid+email'

async function submitPassword(page: Page) {
  await page.locator('#password').fill(password)
  await page.locator('#confirm-password').fill(password)
  await page.getByRole('button', { name: 'Continue' }).click()
}

for (const [path, separator, endpoint, destination] of [
  ['/verify-email', '#', '/api/auth/email/verify', oauth],
  ['/verify-email', '?', '/api/auth/email/verify', device],
  ['/reset-password', '#', '/api/auth/password/reset', '/'],
  ['/reset-password', '?', '/api/auth/password/reset', '/'],
] as const) {
  test(`${path} consumes a ${separator === '#' ? 'fragment' : 'legacy'} link only on submit`, async ({
    page,
  }) => {
    const fields = new URLSearchParams({ token })
    if (destination !== '/') fields.set('return_to', destination)
    const requests: string[] = []
    const submissions: unknown[] = []
    page.on('request', (request) => requests.push(request.url()))
    await page.route(`**${endpoint}`, async (route) => {
      expect(route.request().method()).toBe('POST')
      submissions.push(route.request().postDataJSON())
      await route.fulfill({ status: 204 })
    })
    await page.route(
      (url) => url.pathname === destination.split('?')[0],
      (route) => route.fulfill({ status: 200, contentType: 'text/html', body: 'Complete' }),
    )
    await page.route('**/before-auth', (route) =>
      route.fulfill({ contentType: 'text/html', body: 'Before' }),
    )
    await page.goto('/before-auth')
    await page.goto(`${path}${separator}${fields}`)
    await expect(page.getByRole('button', { name: 'Continue' })).toBeEnabled()
    await expect(page).toHaveURL(path)
    expect(await page.evaluate(() => JSON.stringify(history.state))).not.toContain(token)
    expect(submissions).toEqual([])
    await submitPassword(page)
    await expect(page).toHaveURL(destination)
    expect(submissions).toEqual([{ token, password }])
    await page.goBack()
    await expect(page).toHaveURL('/before-auth')
    if (separator === '#') {
      expect(requests.some((url) => url.includes(token))).toBe(false)
    }
  })
}

test('a trailing-slash reset link cannot reuse its token after a manual reload', async ({
  page,
}) => {
  await page.goto(`/reset-password/#token=${token}`)
  await expect(page.getByRole('button', { name: 'Continue' })).toBeEnabled()
  await expect(page).toHaveURL('/reset-password')
  await page.reload()
  await expect(page.getByRole('button', { name: 'Continue' })).toBeDisabled()
  await expect(page.getByText('Reopen the password reset link from your email.')).toBeVisible()
})

test('a reset token survives an automatic reload after a stale chunk', async ({ page }) => {
  const navigations: string[] = []
  const submissions: unknown[] = []
  page.on('request', (request) => {
    if (request.isNavigationRequest()) navigations.push(new URL(request.url()).pathname)
  })
  await page.route('**/assets/ResetPassword-*.js', (route) => route.fulfill({ status: 404 }), {
    times: 1,
  })
  await page.route('**/api/auth/password/reset', async (route) => {
    submissions.push(route.request().postDataJSON())
    await route.fulfill({ status: 204 })
  })
  await page.route('/', (route) => route.fulfill({ contentType: 'text/html', body: 'Complete' }))

  await page.goto(`/reset-password#token=${token}`, { waitUntil: 'commit' })
  await expect(page.getByRole('button', { name: 'Continue' })).toBeEnabled()
  await expect(page).toHaveURL('/reset-password')
  expect(navigations).toEqual(['/reset-password', '/reset-password'])
  expect(submissions).toEqual([])
  await submitPassword(page)
  await expect(page).toHaveURL('/')
  expect(submissions).toEqual([{ token, password }])
})

test('a tokenless replacement link clears the previous verification form', async ({ page }) => {
  await page.goto(`/verify-email#token=${token}`)
  const submit = page.getByRole('button', { name: 'Continue' })
  await expect(submit).toBeEnabled()
  await page.locator('#password').fill(password)

  await page.goto('/verify-email#return_to=%2Fdevice')
  await expect(submit).toBeDisabled()
  await expect(page.locator('#password')).toHaveValue('')
  await expect(page).toHaveURL('/verify-email')
})

test('a bare # cannot submit the previous reset token when Firefox skips hashchange', async ({
  page,
}) => {
  let submitted = false
  await page.route('**/api/auth/password/reset', async (route) => {
    submitted = true
    await route.fulfill({ status: 401 })
  })
  await page.goto(`/reset-password#token=${token}`)
  await expect(page).toHaveURL('/reset-password')
  await page.evaluate(() => {
    window.history.replaceState(window.history.state, '', '/reset-password#')
  })
  await submitPassword(page)
  await expect(page).toHaveURL('/reset-password')
  await expect(page.getByRole('button', { name: 'Continue' })).toBeDisabled()
  expect(submitted).toBe(false)
})

test('opening a new reset link in the same tab replaces the old credential and form', async ({
  page,
}) => {
  await page.goto('/reset-password#token=old')
  await expect(page.getByRole('button', { name: 'Continue' })).toBeEnabled()
  await page.locator('#password').fill(password)
  await page.goto('/reset-password#token=fresh')
  await expect(page).toHaveURL('/reset-password')
  await expect(page.locator('#password')).toHaveValue('')
  const submissions: unknown[] = []
  await page.route('**/api/auth/password/reset', async (route) => {
    submissions.push(route.request().postDataJSON())
    await route.fulfill({
      status: 401,
      json: { code: 'unauthorized', error: 'invalid or expired token' },
    })
  })
  await submitPassword(page)
  await expect(page.getByText('invalid or expired token')).toBeVisible()
  expect(submissions).toEqual([{ token: 'fresh', password }])
})
