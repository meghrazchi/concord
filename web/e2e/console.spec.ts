import { expect, test } from '@playwright/test'
import { expectAccessible, resetMock, signIn } from './helpers'

test.beforeEach(async ({ page }) => {
  await resetMock(page)
})

const labelsFor = async (page: import('@playwright/test').Page) =>
  page.getByRole('navigation', { name: 'Console' }).getByRole('link').allInnerTexts()

test('the menus follow the role table of ADR-007', async ({ page }) => {
  await signIn(page, 'owner@example.test')
  expect(await labelsFor(page)).toHaveLength(15)
  await page.getByRole('button', { name: 'Sign out' }).click()

  await signIn(page, 'dev@example.test')
  expect(await labelsFor(page)).toEqual([
    'Overview',
    'Domains',
    'Senders',
    'API keys and SMTP',
    'Webhooks',
    'Templates',
    'Deliverability',
    'Integrations',
  ])
  await page.getByRole('button', { name: 'Sign out' }).click()

  await signIn(page, 'marketer@example.test')
  expect(await labelsFor(page)).toEqual([
    'Overview',
    'Templates',
    'Contacts and audiences',
    'Campaigns',
    'Deliverability',
  ])
  await page.getByRole('button', { name: 'Sign out' }).click()

  await signIn(page, 'mailbox@example.test')
  expect(await labelsFor(page)).toEqual(['Security', 'Own mailbox'])
  await expect(page.getByText('This page is not part of your role')).toBeVisible()
})

test('domains: add one, see its DNS records, verify it, and open a dispute for a taken name', async ({
  page,
}) => {
  await signIn(page)
  await page.goto('/domains/')
  await page.getByLabel('Domain name').first().fill('shop.example')
  await page.getByRole('button', { name: 'Add domain' }).click()
  await expect(page.getByRole('heading', { name: 'DNS records for shop.example' })).toBeVisible()
  await expect(page.getByRole('cell', { name: /v=spf1/ })).toBeVisible()
  await page.getByRole('button', { name: 'Verify new.example' }).click()
  await expect(page.getByRole('row', { name: /new\.example.*active/ })).toBeVisible()

  await page.getByLabel('Domain name').first().fill('taken.example')
  await page.getByRole('button', { name: 'Add domain' }).click()
  await expect(page.getByText('already verified by another organization')).toBeVisible()
  await page.getByRole('button', { name: 'Open a dispute' }).click()
  await page.getByLabel('How staff can reach you').fill('ops@mine.example')
  await page.getByRole('button', { name: 'Open dispute' }).click()
  await expect(page.getByText('Publish this record as evidence')).toBeVisible()
  await expectAccessible(page)
})

test('API keys: the secret is shown once and the key can be revoked', async ({ page }) => {
  await signIn(page)
  await page.goto('/keys/')
  await page.getByLabel('Name', { exact: true }).fill('CI')
  await page.getByRole('button', { name: 'Create key' }).click()
  await expect(page.getByText('concord_live_zz99_SECRETVALUE')).toBeVisible()
  await page.getByRole('button', { name: 'I have saved it' }).click()
  await expect(page.getByText('concord_live_zz99_SECRETVALUE')).toHaveCount(0)
})

test('settings come from the catalog: range errors, source, and staff overrides are read-only', async ({
  page,
}) => {
  await signIn(page)
  await page.goto('/deliverability/')
  await expect(page.getByText('Set by Concord staff (read-only)')).toBeVisible()
  await expect(page.getByLabel('New value for sending.mcp_hourly_budget')).toHaveCount(0)
  await page.getByLabel('New value for sending.daily_quota').fill('99999')
  await page.getByRole('button', { name: 'Save' }).first().click()
  await expect(page.getByText('The value must be at most 5000.')).toBeVisible()
  await page.getByLabel('New value for sending.daily_quota').fill('2000')
  await page.getByRole('button', { name: 'Save' }).first().click()
  await expect(page.getByText('Set by your organization')).toBeVisible()
})

test('team: invite a member and withdraw the invitation', async ({ page }) => {
  await signIn(page)
  await page.goto('/team/')
  await page.getByLabel('Email address').fill('new@example.test')
  await page.getByRole('button', { name: 'Send invitation' }).click()
  await expect(page.getByRole('cell', { name: 'new@example.test', exact: true })).toBeVisible()
  await page.getByRole('button', { name: /Withdraw invitation for new@example.test/ }).click()
  await expect(page.getByRole('cell', { name: 'new@example.test', exact: true })).toHaveCount(0)
})

test('billing opens only Stripe pages', async ({ page }) => {
  await signIn(page)
  await page.goto('/billing/')
  await expect(page.getByText('Your plan is')).toBeVisible()
  await page.route('https://billing.stripe.com/**', (route) =>
    route.fulfill({ status: 200, contentType: 'text/html', body: '<title>stripe</title>' }),
  )
  await page.getByRole('button', { name: 'Open the Stripe customer portal' }).click()
  await expect(page).toHaveURL(/^https:\/\/billing\.stripe\.com\//)
})

test('templates: the preview renders in a sandboxed frame and runs nothing from the message', async ({
  page,
}) => {
  await signIn(page)
  await page.goto('/templates/')
  const title = await page.title()
  await page.getByRole('button', { name: 'Preview Receipt' }).click()
  const frame = page.locator('iframe[title="Rendered Receipt"]')
  await expect(frame).toHaveAttribute(
    'sandbox',
    'allow-scripts allow-popups allow-popups-to-escape-sandbox',
  )
  const inner = page.frameLocator('iframe[title="Rendered Receipt"]')
  await expect(inner.getByRole('heading', { name: 'Order 1042' })).toBeVisible()
  expect(await inner.locator('body script, body [src], body [srcset]').count()).toBe(0)
  expect(await inner.locator('a[href^="javascript"]').count()).toBe(0)
  await expect(inner.getByRole('link', { name: 'good' })).toHaveAttribute('rel', /noopener/)
  expect(await page.title()).toBe(title)
})

test('a /v1 page reads real data with the session, and a lost session signs out', async ({
  page,
}) => {
  await signIn(page)
  await page.goto('/webhooks/')
  await expect(page.getByRole('heading', { name: 'Webhooks' })).toBeVisible()
  await expect(page.getByText('The request failed')).toHaveCount(0)
  await page.context().clearCookies()
  await page.reload()
  await expect(page).toHaveURL(/\/login\//)
})
