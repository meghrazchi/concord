import { expect, test } from '@playwright/test'
import { expectAccessible, resetMock, signIn, watchViolations } from './helpers'

const consolePages: { path: string; heading: string }[] = [
  { path: '/', heading: 'Overview' },
  { path: '/domains/', heading: 'Domains' },
  { path: '/senders/', heading: 'Senders' },
  { path: '/mailboxes/', heading: 'Users and mailboxes' },
  { path: '/team/', heading: 'Team and roles' },
  { path: '/keys/', heading: 'API keys and SMTP' },
  { path: '/webhooks/', heading: 'Webhooks' },
  { path: '/templates/', heading: 'Templates' },
  { path: '/contacts/', heading: 'Contacts and audiences' },
  { path: '/campaigns/', heading: 'Campaigns' },
  { path: '/deliverability/', heading: 'Deliverability' },
  { path: '/security/', heading: 'Security' },
  { path: '/compliance/', heading: 'Compliance and privacy' },
  { path: '/billing/', heading: 'Billing and usage' },
  { path: '/integrations/', heading: 'Integrations' },
]

test.beforeEach(async ({ page }) => {
  await resetMock(page)
})

test('the sign-in page is accessible and the console redirects to it without a session', async ({
  page,
}) => {
  const violations = watchViolations(page)
  await page.goto('/domains/')
  await expect(page).toHaveURL(/\/login\/$/)
  await expect(page.getByRole('heading', { name: 'Sign in to the console' })).toBeVisible()
  await expectAccessible(page)
  expect(violations()).toEqual([])
})

for (const { path, heading } of consolePages) {
  test(`${heading} page is accessible, under the CSP, and has no failed requests`, async ({
    page,
  }) => {
    const violations = watchViolations(page)
    await signIn(page)
    await page.goto(path)
    await expect(page.getByRole('heading', { level: 1, name: heading })).toBeVisible()
    await expect(page.getByText('Loading…')).toHaveCount(0)
    await expectAccessible(page)
    expect(violations()).toEqual([])
  })
}

const accountPages: { path: string; heading: string | RegExp }[] = [
  { path: '/signup/', heading: 'Create an account' },
  { path: '/forgot-password/', heading: 'Reset your password' },
  { path: '/verify-email/#token=tok_verify', heading: 'Confirm your address' },
  { path: '/reset-password/#token=tok_reset', heading: 'Choose your password' },
  { path: '/accept-invitation/#token=tok_invite', heading: 'Accept an invitation' },
]

for (const { path, heading } of accountPages) {
  test(`${path.split('#')[0]} is accessible, under the CSP, and has no failed requests`, async ({
    page,
  }) => {
    const violations = watchViolations(page)
    await page.goto(path)
    await expect(page.getByRole('heading', { level: 1, name: heading })).toBeVisible()
    await expect(page.getByText('Loading…')).toHaveCount(0)
    await expectAccessible(page)
    expect(violations()).toEqual([])
  })
}

test('the webmail pages are accessible', async ({ page }) => {
  const violations = watchViolations(page)
  await page.goto('/webmail/')
  await expect(page.getByRole('heading', { level: 1, name: 'Webmail' })).toBeVisible()
  await expectAccessible(page)
  expect(violations()).toEqual([])
})

test('the 404 page is accessible', async ({ page }) => {
  await page.goto('/nowhere/')
  await expect(page.getByRole('heading', { name: 'Page not found' })).toBeVisible()
  await expectAccessible(page)
})
