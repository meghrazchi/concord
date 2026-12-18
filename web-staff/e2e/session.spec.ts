import { expect, test } from '@playwright/test'
import { assertIdentity, recordedWrites, resetMock, signIn, watchViolations } from './helpers'

test.beforeEach(async ({ page }) => {
  await resetMock(page)
})

test('without a session the console shows the signed-out screen, and the proxy gate holds', async ({
  page,
}) => {
  const violations = watchViolations(page)
  await page.goto('/')
  await expect(page.getByRole('heading', { name: 'You are signed out' })).toBeVisible()
  await expect(page.getByRole('navigation', { name: 'Staff console' })).toHaveCount(0)
  // The proxy asserts nobody: starting a session is refused and says why.
  await page.getByRole('button', { name: 'Start a staff session' }).click()
  await expect(
    page.getByRole('alert').filter({ hasText: 'No staff identity was asserted' }),
  ).toBeVisible()
  await expect(page.getByRole('heading', { name: 'You are signed out' })).toBeVisible()
  expect(violations()).toEqual([])
})

test('a session lives in an HttpOnly, SameSite=Strict cookie only: nothing in web storage', async ({
  page,
  context,
}) => {
  await signIn(page, 'admin')
  const cookie = (await context.cookies()).find((c) => c.name === 'concord_staff_session')
  expect(cookie).toBeDefined()
  expect(cookie?.httpOnly).toBe(true)
  expect(cookie?.secure).toBe(true)
  expect(cookie?.sameSite).toBe('Strict')
  expect(cookie?.path).toBe('/admin/v1')
  const visible = await page.evaluate(() => ({
    cookie: document.cookie,
    local: Object.keys(localStorage),
    session: Object.keys(sessionStorage),
  }))
  expect(visible.cookie).not.toContain('concord_staff_session')
  expect(visible.local).toEqual([])
  expect(visible.session).toEqual([])
})

test('a reload keeps the session; a lost session returns to the signed-out screen', async ({
  page,
}) => {
  await signIn(page, 'admin', '/tenants/')
  await page.reload()
  await expect(page.getByRole('heading', { level: 1, name: 'Tenants' })).toBeVisible()
  const lost = await page.request.post('/__mock/expire')
  expect(lost.status()).toBe(204)
  await page.reload()
  await expect(page.getByRole('heading', { name: 'You are signed out' })).toBeVisible()
  await expect(page.getByText('There is no staff session in this browser.')).toBeVisible()
})

test('a session that ends while the page is open returns to the signed-out screen', async ({
  page,
}) => {
  await signIn(page, 'admin', '/disputes/')
  await expect(page.getByRole('table', { name: /Domain disputes/ })).toBeVisible()
  await page.request.post('/__mock/expire')
  await page.getByLabel('Status').selectOption('')
  await expect(page.getByRole('heading', { name: 'You are signed out' })).toBeVisible()
  await expect(page.getByText('Your staff session ended or expired.')).toBeVisible()
  // Re-authenticating through the proxy starts a new session.
  await page.getByRole('button', { name: 'Start a staff session' }).click()
  await expect(page.getByRole('navigation', { name: 'Staff console' })).toBeVisible()
})

test('signing out clears the session and says the proxy still holds the identity', async ({
  page,
}) => {
  await signIn(page, 'admin')
  await page.getByRole('button', { name: 'Sign out' }).click()
  await expect(page.getByRole('heading', { name: 'You are signed out' })).toBeVisible()
  await expect(page.getByText('Your access proxy may still hold your identity.')).toBeVisible()
  await page.reload()
  await expect(page.getByRole('heading', { name: 'You are signed out' })).toBeVisible()
})

test('unsafe requests need the CSRF header and the console origin: the mock refuses them otherwise', async ({
  page,
}) => {
  await signIn(page, 'admin')
  const statuses = await page.evaluate(async () => {
    const call = (headers: Record<string, string>) =>
      fetch('/admin/v1/organizations/org_1/resume', {
        method: 'POST',
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/json', ...headers },
        body: JSON.stringify({ reason: 'Test of the CSRF gate', ticket: 'SUP-1' }),
      }).then((response) => response.status)
    return { withoutToken: await call({}), wrongToken: await call({ 'X-Concord-CSRF': 'nope' }) }
  })
  expect(statuses).toEqual({ withoutToken: 403, wrongToken: 403 })
  const { writes, refused } = await recordedWrites(page)
  expect(writes).toEqual([])
  expect(refused).toBe(2)
})

test('a staff member the roster does not know cannot start a session', async ({ page }) => {
  await assertIdentity(page, undefined)
  await page.goto('/tenants/')
  await expect(page.getByRole('heading', { name: 'You are signed out' })).toBeVisible()
})
