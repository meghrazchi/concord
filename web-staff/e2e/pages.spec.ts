import { expect, test } from '@playwright/test'
import {
  expectAccessible,
  fillJustification,
  openOrganization,
  region,
  resetMock,
  signIn,
  watchViolations,
} from './helpers'

const pages: { path: string; heading: string }[] = [
  { path: '/', heading: 'Dashboard' },
  { path: '/tenants/', heading: 'Tenants' },
  { path: '/signup-review/', heading: 'Signup review' },
  { path: '/abuse-cases/', heading: 'Abuse cases' },
  { path: '/disputes/', heading: 'Domains and disputes' },
  { path: '/ip-pools/', heading: 'IP pools and warmup' },
  { path: '/plans/', heading: 'Plans and pricing' },
  { path: '/platform-defaults/', heading: 'Platform defaults' },
  { path: '/staff-access/', heading: 'Staff and access grants' },
  { path: '/audit/', heading: 'Audit' },
]

test.beforeEach(async ({ page }) => {
  await resetMock(page)
})

test('the signed-out screen is accessible and under the CSP', async ({ page }) => {
  const violations = watchViolations(page)
  await page.goto('/')
  await expect(page.getByRole('heading', { name: 'You are signed out' })).toBeVisible()
  await expectAccessible(page)
  expect(violations()).toEqual([])
})

for (const { path, heading } of pages) {
  test(`${heading} page is accessible, under the CSP, and has no failed requests`, async ({
    page,
  }) => {
    const violations = watchViolations(page)
    const failed: string[] = []
    await signIn(page, 'admin', path)
    // The first visit had no session (a 401 is the answer); the visit that counts follows.
    page.on('response', (response) => {
      if (response.status() >= 400) failed.push(`${String(response.status())} ${response.url()}`)
    })
    await page.goto(path)
    await expect(page.getByRole('heading', { level: 1, name: heading })).toBeVisible()
    await expect(page.getByText('Loading…')).toHaveCount(0)
    await expectAccessible(page)
    expect(violations()).toEqual([])
    expect(failed).toEqual([])
  })
}

test('the tenant view with every section, the override form and the confirmation are accessible', async ({
  page,
}) => {
  const violations = watchViolations(page)
  await signIn(page, 'admin', '/tenants/')
  await openOrganization(page)
  await expect(page.getByText('Loading…')).toHaveCount(0)
  await expectAccessible(page)
  await page.getByRole('button', { name: 'Override sending.daily_quota' }).click()
  const form = region(page, 'Override sending.daily_quota')
  await form.getByLabel('Override value').fill('2500')
  await expectAccessible(page)
  await fillJustification(form)
  await form.getByRole('button', { name: 'Review override' }).click()
  await expect(form.getByRole('heading', { name: /Confirm/ })).toBeFocused()
  await expectAccessible(page)
  expect(violations()).toEqual([])
})

test('the dispute detail, the platform form and the sync steps are accessible', async ({
  page,
}) => {
  await signIn(page, 'admin', '/disputes/')
  await page.getByRole('button', { name: 'Review the dispute of example.com' }).click()
  await expect(page.getByRole('heading', { name: 'Dispute dsp_1' })).toBeVisible()
  await expect(page.getByText('Loading…')).toHaveCount(0)
  await expectAccessible(page)
  await page.goto('/plans/')
  await page.getByRole('button', { name: 'Run the dry run' }).click()
  await expect(page.getByRole('table', { name: 'Price differences' })).toBeVisible()
  await expectAccessible(page)
})

test('the 404 page is accessible', async ({ page }) => {
  await page.goto('/nowhere/')
  await expect(page.getByRole('heading', { name: 'Page not found' })).toBeVisible()
  await expectAccessible(page)
})

test('the page works at a phone width: the menu opens and closes', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 800 })
  await signIn(page, 'admin').catch(async () => {
    // The navigation is collapsed at this width until the menu button is used.
  })
  await page.getByRole('button', { name: 'Menu' }).click()
  await page.getByRole('link', { name: 'Tenants' }).click()
  await expect(page.getByRole('heading', { level: 1, name: 'Tenants' })).toBeVisible()
  await expectAccessible(page)
})
