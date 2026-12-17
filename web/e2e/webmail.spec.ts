import { expect, test } from '@playwright/test'
import { expectAccessible, resetMock, watchViolations } from './helpers'

test.beforeEach(async ({ page }) => {
  await resetMock(page)
})

async function signInToMailbox(page: import('@playwright/test').Page) {
  await page.goto('/webmail/')
  await page.getByLabel('Mailbox address').fill('mail@example.test')
  await page.getByLabel('App password').fill('app-pass-1234')
  await page.getByRole('button', { name: 'Sign in', exact: true }).click()
  await expect(page.getByRole('navigation', { name: 'Mailboxes' })).toBeVisible()
}

test('a wrong app password is refused with a message', async ({ page }) => {
  await page.goto('/webmail/')
  await page.getByLabel('Mailbox address').fill('mail@example.test')
  await page.getByLabel('App password').fill('nope')
  await page.getByRole('button', { name: 'Sign in', exact: true }).click()
  await expect(page.locator('[role=alert]:not(#__next-route-announcer__)')).toContainText(
    'not accepted',
  )
})

test('mailboxes, messages and an HTML message in the sandboxed viewer', async ({ page }) => {
  const violations = watchViolations(page)
  await signInToMailbox(page)
  await expect(page.getByRole('button', { name: /Inbox/ })).toBeVisible()
  await page.getByRole('button', { name: /Welcome to Concord/ }).click()
  const frame = page.frameLocator('iframe[title="Message content"]')
  await expect(frame.getByText('Your mailbox is ready')).toBeVisible()
  expect(await frame.locator('body script, body [src], body [srcset]').count()).toBe(0)
  await expect(page.locator('iframe[title="Message content"]')).toHaveAttribute(
    'sandbox',
    /^allow-scripts allow-popups/,
  )
  await expect(page.locator('iframe[title="Message content"]')).not.toHaveAttribute(
    'sandbox',
    /allow-same-origin/,
  )
  await expectAccessible(page)
  expect(violations()).toEqual([])
})

test('plain text messages render as text and compose sends plain text', async ({ page }) => {
  await signInToMailbox(page)
  await page.getByRole('button', { name: /Plain note/ }).click()
  await expect(page.getByRole('article').getByText('See you tomorrow')).toBeVisible()
  await page.getByRole('button', { name: 'Compose' }).click()
  await page.getByLabel('To').fill('bob@example.org')
  await page.getByLabel('Subject').fill('Hello')
  await page.getByLabel('Message (plain text)').fill('Hi Bob')
  await page.getByRole('button', { name: 'Send', exact: true }).click()
  await expect(page.getByText('handed to the mail server')).toBeVisible()
  const sent = (await (await page.request.get('/__mock/sent')).json()) as {
    subject: string
    bodyValues: { body: { value: string } }
  }[]
  expect(sent).toHaveLength(1)
  expect(sent[0]?.subject).toBe('Hello')
  expect(sent[0]?.bodyValues.body.value).toBe('Hi Bob')
})

test('the mailbox credentials never reach storage', async ({ page }) => {
  await signInToMailbox(page)
  const stored = await page.evaluate(
    () =>
      JSON.stringify(Object.entries(localStorage)) +
      JSON.stringify(Object.entries(sessionStorage)) +
      document.cookie,
  )
  expect(stored).not.toContain('app-pass-1234')
})
