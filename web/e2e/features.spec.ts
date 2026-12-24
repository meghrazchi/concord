import { readFile } from 'node:fs/promises'
import { expect, test } from '@playwright/test'
import { expectAccessible, resetMock, signIn, watchViolations } from './helpers'

test.beforeEach(async ({ page }) => {
  await resetMock(page)
})

test('templates: build with blocks, validate, publish and publish an older version', async ({
  page,
}) => {
  const violations = watchViolations(page)
  await signIn(page)
  await page.goto('/templates/')
  await page.getByRole('button', { name: 'New template' }).click()
  await page.getByLabel('Slug').fill('welcome')
  await page.getByLabel('Template name').fill('Welcome')
  await page.getByLabel('Subject').fill('Hello {{ name }}')
  await page.getByLabel('Block 1 text').fill('Welcome')
  await page.getByLabel('Block 2 text').fill('Glad you are here, {{ name }}.')
  await page.getByRole('button', { name: 'Add button' }).click()
  await page.getByLabel('Block 3 text').fill('Start')
  await page.getByLabel('Block 3 address').fill('https://example.com/start')
  await page.getByRole('button', { name: 'Up block 3' }).click()
  await expect(page.getByText('Block 2: Button')).toBeVisible()
  await page.getByRole('button', { name: 'Validate and preview' }).click()
  await expect(page.getByText('Content check: pass (score 1)')).toBeVisible()
  await expectAccessible(page)

  await page.getByRole('button', { name: 'Save and publish' }).click()
  await expect(page.getByText('Version 1 saved and published.')).toBeVisible()
  await page.getByRole('button', { name: 'Save draft' }).click()
  await expect(page.getByText('Version 2 saved as a draft.')).toBeVisible()

  await page.getByRole('button', { name: 'Versions of Welcome' }).click()
  await page.getByRole('button', { name: 'Publish version 2' }).click()
  await expect(page.getByRole('row', { name: /^2 .*active/ })).toBeVisible()
  await page.getByRole('button', { name: 'Edit version 1' }).click()
  await expect(page.getByLabel('Block 3 text')).toHaveValue('Glad you are here, {{ name }}.')
  await page.getByLabel('Editor').selectOption('mjml')
  await expect(page.getByLabel('MJML source')).toHaveValue(/<mj-button href="https:\/\/example/)
  await page.getByLabel('MJML source').fill('{% include "x" %}')
  await page.getByRole('button', { name: 'Validate and preview' }).click()
  await expect(page.getByText('The tag include is not allowed.')).toBeVisible()
  await expectAccessible(page)
  expect(violations().filter((v) => !v.includes('422'))).toEqual([])
})

test('contacts: add, import a CSV, export and erase', async ({ page }) => {
  const violations = watchViolations(page)
  await signIn(page)
  await page.goto('/contacts/')
  await page.getByLabel('Contact email').fill('new@example.org')
  await page.getByLabel('Consent source').fill('signup-form')
  await page.getByLabel('Consent date').fill('2026-12-01')
  await page.getByRole('button', { name: 'Save contact' }).click()
  await expect(page.getByText('new@example.org saved.')).toBeVisible()

  await page.getByLabel('CSV file').setInputFiles({
    name: 'people.csv',
    mimeType: 'text/csv',
    buffer: Buffer.from('email,consent_source,consent_at\na@example.org,form,2026-01-01\n'),
  })
  await page.getByRole('button', { name: 'Import contacts' }).click()
  await expect(page.getByText('Import queued')).toBeVisible()
  await page.getByRole('button', { name: 'Check progress' }).click()
  await expect(page.getByText('Row 3: INVALID_EMAIL email')).toBeVisible()

  const download = page.waitForEvent('download')
  await page.getByRole('button', { name: 'Export sam@example.org' }).click()
  const file = await (await download).path()
  expect(await readFile(file, 'utf8')).toContain('sam@example.org')

  await page.getByRole('button', { name: 'Erase sam@example.org' }).click()
  await page.getByRole('button', { name: 'Confirm erase sam@example.org' }).click()
  await expect(page.getByRole('cell', { name: 'sam@example.org' })).toHaveCount(0)
  await expectAccessible(page)
  expect(violations()).toEqual([])
})

test('audiences: a segment is previewed and saved, a static one gets members', async ({ page }) => {
  await signIn(page)
  await page.goto('/contacts/')
  await page.getByRole('button', { name: 'New audience' }).click()
  await page.getByLabel('Audience name').fill('Berliners')
  await page.getByLabel('Kind').selectOption('segment')
  await page.getByLabel('Condition 1 field').selectOption('timezone')
  await page.getByLabel('Condition 1 value').fill('Europe/Berlin')
  await page.getByRole('button', { name: 'Preview matches' }).click()
  await expect(page.getByText('1 matching contacts')).toBeVisible()
  await expectAccessible(page)
  await page.getByRole('button', { name: 'Save audience' }).click()
  await expect(page.getByRole('cell', { name: 'Berliners', exact: true })).toBeVisible()

  await page.getByRole('button', { name: 'Members of Readers' }).click()
  await page.getByRole('checkbox', { name: 'kim@example.org' }).check()
  await page.getByRole('button', { name: 'Add to audience' }).click()
  await expect(page.getByRole('button', { name: 'Remove kim@example.org' })).toBeVisible()
  await expectAccessible(page)
})

test('campaigns: create, edit, send, pause, resume and cancel', async ({ page }) => {
  const violations = watchViolations(page)
  await signIn(page, 'marketer@example.test')
  await page.goto('/campaigns/')
  await page.getByRole('button', { name: 'New campaign' }).click()
  await page.getByLabel('Campaign name').fill('January news')
  await page.getByLabel('Sending domain').selectOption('dom_1')
  await page.getByLabel('From address').fill('news@example.com')
  await page.getByLabel('Audience').selectOption('aud_1')
  await page.getByLabel('Template').selectOption('news')
  await expectAccessible(page)
  await page.getByRole('button', { name: 'Save draft' }).click()

  await page.getByRole('button', { name: 'Edit January news' }).click()
  await page.getByLabel('Campaign name').fill('January letter')
  await page.getByRole('button', { name: 'Save draft' }).click()
  await page.getByRole('button', { name: 'Schedule January letter' }).click()
  await page.getByRole('button', { name: 'Send now' }).click()
  await page.getByRole('button', { name: 'Pause January letter' }).click()
  await page.getByRole('button', { name: 'Resume January letter' }).click()
  await page.getByRole('button', { name: 'Cancel January letter' }).click()
  await page.getByRole('button', { name: 'Confirm cancel January letter' }).click()
  await expect(page.getByRole('row', { name: /January letter canceled/ })).toBeVisible()
  await expectAccessible(page)
  expect(violations()).toEqual([])
})

test('credits: balance, ledger and a purchase on a Stripe page', async ({ page }) => {
  await signIn(page)
  await page.goto('/billing/')
  await expect(page.getByRole('cell', { name: 'Welcome credit' })).toBeVisible()
  await expectAccessible(page)
  await page.route('https://checkout.stripe.com/**', (route) =>
    route.fulfill({ status: 200, contentType: 'text/html', body: '<title>stripe</title>' }),
  )
  await page.getByLabel('Amount to buy (USD)').fill('12.50')
  await page.getByRole('button', { name: 'Buy credits on Stripe' }).click()
  await expect(page).toHaveURL(/cs_test_1250$/)
})

test('security: turn the authenticator app on with recovery codes, then off', async ({ page }) => {
  await signIn(page)
  await page.goto('/security/')
  await page.getByLabel('Password to set up the authenticator app').fill('correct horse battery')
  await page.getByRole('button', { name: 'Set up authenticator app' }).click()
  await expect(page.getByText('JBSWY3DPEHPK3PXP', { exact: true })).toBeVisible()
  await expectAccessible(page)
  await page.getByLabel('Code from the app').fill('123456')
  await page.getByRole('button', { name: 'Turn on' }).click()
  await expect(page.getByText('cccc-dddd')).toBeVisible()
  await page.getByRole('button', { name: 'I have saved them' }).click()
  await page.getByLabel('Password to turn the authenticator app off').fill('correct horse battery')
  await page.getByLabel('Code or recovery code').fill('aaaa-bbbb')
  await page.getByRole('button', { name: 'Turn off' }).click()
  await expect(page.getByRole('button', { name: 'Set up authenticator app' })).toBeVisible()
})

test('webmail: search with the console session and download an attachment', async ({ page }) => {
  const violations = watchViolations(page)
  await signIn(page)
  await page.goto('/webmail/')
  await page.getByLabel('Search words').fill('invoice')
  await page.getByRole('button', { name: 'Search', exact: true }).click()
  await expect(page.getByRole('cell', { name: 'Invoice 42' })).toBeVisible()

  await page.getByLabel('Mailbox address').fill('mail@example.test')
  await page.getByLabel('App password').fill('app-pass-1234')
  await page.getByRole('button', { name: /^Sign in/ }).click()
  await page.getByRole('button', { name: /Welcome to Concord/ }).click()
  const download = page.waitForEvent('download')
  await page.getByRole('button', { name: 'Download guide.txt' }).click()
  expect((await download).suggestedFilename()).toBe('guide.txt')
  await expectAccessible(page)
  expect(violations()).toEqual([])
})
