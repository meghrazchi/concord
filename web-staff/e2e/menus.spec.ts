import { expect, test } from '@playwright/test'
import { type Role, resetMock, signIn } from './helpers'

// ADR-026 addendum, menus by staff role.
const menusByRole: Record<Role, string[]> = {
  admin: [
    'Dashboard',
    'Tenants',
    'Signup review',
    'Abuse cases',
    'Domains and disputes',
    'IP pools and warmup',
    'Plans and pricing',
    'Platform defaults',
    'Staff and access grants',
    'Audit',
  ],
  sre: ['Dashboard', 'IP pools and warmup', 'Platform defaults', 'Audit'],
  abuse: ['Tenants', 'Signup review', 'Abuse cases', 'Domains and disputes'],
  support: ['Tenants', 'Staff and access grants'],
}

test.beforeEach(async ({ page }) => {
  await resetMock(page)
})

for (const [role, labels] of Object.entries(menusByRole) as [Role, string[]][]) {
  test(`the ${role} role sees exactly its menus`, async ({ page }) => {
    await signIn(page, role)
    const nav = page.getByRole('navigation', { name: 'Staff console' })
    await expect(nav.getByRole('link')).toHaveText(labels)
    await expect(page.getByText(`stf-${role}`)).toBeVisible()
  })
}

test('a role without the Dashboard lands on its first menu', async ({ page }) => {
  await signIn(page, 'support')
  await expect(page).toHaveURL(/\/tenants\/$/)
  await expect(page.getByRole('heading', { level: 1, name: 'Tenants' })).toBeVisible()
})

test('a page outside the role says so and links to an allowed menu', async ({ page }) => {
  await signIn(page, 'support', '/tenants/')
  await page.goto('/plans/')
  await expect(page.getByText('This page is not part of your role')).toBeVisible()
  await page.getByRole('link', { name: 'Go to Tenants' }).click()
  await expect(page).toHaveURL(/\/tenants\/$/)
})

test('menus without a backing show "not available yet", never made-up data', async ({ page }) => {
  await signIn(page, 'admin')
  for (const [path, title] of [
    ['/', 'Dashboard'],
    ['/signup-review/', 'Signup review'],
    ['/abuse-cases/', 'Abuse cases'],
    ['/ip-pools/', 'IP pools and warmup'],
    ['/staff-access/', 'Staff and access grants'],
  ] as const) {
    await page.goto(path)
    await expect(page.getByRole('heading', { level: 1, name: title })).toBeVisible()
    await expect(page.getByText(`${title} is not available yet`)).toBeVisible()
    await expect(page.getByRole('table')).toHaveCount(0)
  }
})

test('a role sees only the writes its permissions allow', async ({ page }) => {
  await signIn(page, 'abuse', '/tenants/')
  await page.getByLabel('Organization ID').fill('org_1')
  await page.getByRole('button', { name: 'Open organization' }).click()
  const lifecycle = page.getByRole('region', { name: 'Suspend, resume and plan' })
  await expect(lifecycle.getByLabel('Action')).toContainText('Suspend')
  await expect(lifecycle.getByLabel('Action')).not.toContainText('Change plan')
  await expect(page.getByRole('button', { name: /^Override / })).toHaveCount(0)
  await expect(page.getByRole('button', { name: /^Reverse entry/ })).toHaveCount(0)
  await expect(
    page.getByText('Your role can read credits but not grant or reverse them.'),
  ).toBeVisible()
})

test('support can read but not change anything', async ({ page }) => {
  await signIn(page, 'support', '/tenants/')
  await page.getByLabel('Organization ID').fill('org_1')
  await page.getByRole('button', { name: 'Open organization' }).click()
  await expect(page.getByText('Your role cannot change this organization.')).toBeVisible()
  await expect(page.getByRole('table', { name: /Settings of org_1/ })).toBeVisible()
  await expect(page.getByRole('button', { name: /^Override / })).toHaveCount(0)
})

test('the Audit page filters the log and pages through it', async ({ page }) => {
  await signIn(page, 'sre', '/audit/')
  const table = page.getByRole('table', { name: 'Audit events, newest first' })
  await expect(table.getByRole('cell', { name: 'org.suspend' })).toBeVisible()
  await page.getByRole('button', { name: 'Load more' }).click()
  await expect(table.getByRole('cell', { name: 'settings.override' })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Load more' })).toHaveCount(0)
  await page.getByLabel('Done by').selectOption('')
  await page.getByLabel('Action').fill('privacy.')
  await page.getByRole('button', { name: 'Apply filters' }).click()
  await expect(table.getByRole('cell', { name: 'privacy.export_request' })).toBeVisible()
  await expect(table.getByRole('cell', { name: 'org.suspend' })).toHaveCount(0)
})
