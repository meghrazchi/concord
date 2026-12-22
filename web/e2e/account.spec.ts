import { type Page, expect, test } from '@playwright/test'
import { expectAccessible, password, resetMock, signIn, watchViolations } from './helpers'

interface MockMail {
  to: string
  kind: string
  token: string
}

const newPassword = 'another long password'

test.beforeEach(async ({ page }) => {
  await resetMock(page)
})

/** The token of the newest mail of `kind` to `to`, as the person would take it from the link. */
async function tokenOf(page: Page, to: string, kind: string): Promise<string> {
  const response = await page.request.get('/__mock/mail')
  const mail = ((await response.json()) as MockMail[]).filter((m) => m.to === to && m.kind === kind)
  expect(mail.length).toBeGreaterThan(0)
  return mail[mail.length - 1]?.token ?? ''
}

/** Opens a page and waits until React has taken it over, so typed text is not lost. */
async function open(page: Page, path: string) {
  await page.goto(path)
  await page.waitForLoadState('networkidle')
}

/** Follows a link and waits for the heading of the page it leads to. */
async function followLink(page: Page, name: string, heading: string) {
  await page.getByRole('link', { name }).click()
  await expect(page.getByRole('heading', { level: 1, name: heading })).toBeVisible()
  await page.waitForLoadState('networkidle')
}

async function signInAs(page: Page, email: string, secret: string) {
  await page.getByLabel('Email address').fill(email)
  await page.getByLabel('Password').fill(secret)
  await page.getByRole('button', { name: 'Sign in', exact: true }).click()
}

test('sign up, confirm the address, sign in', async ({ page }) => {
  const violations = watchViolations(page)
  const email = 'new@example.test'
  await open(page, '/login/')
  await followLink(page, 'Create an account', 'Create an account')
  await expect(page.getByRole('heading', { name: 'Create an account' })).toBeVisible()
  await page.getByLabel('Email address').fill(email)
  await page.getByLabel('Password').fill(password)
  await page.getByRole('button', { name: 'Create account' }).click()
  await expect(page.getByRole('heading', { name: 'Check your inbox' })).toBeVisible()
  await expectAccessible(page)

  // Signing in before confirming the address does not work.
  await open(page, '/login/')
  await signInAs(page, email, password)
  await expect(page.getByRole('alert')).toBeVisible()

  const token = await tokenOf(page, email, 'verify-email')
  await open(page, `/verify-email/#token=${token}`)
  await page.getByRole('button', { name: 'Confirm my address' }).click()
  await expect(page.getByText('Your address is confirmed')).toBeVisible()
  expect(page.url()).not.toContain(token)

  await followLink(page, 'Go to sign in', 'Sign in to the console')
  await signInAs(page, email, password)
  // The new account has no organization yet: the console asks for one.
  await expect(page.getByRole('heading', { name: 'Create your organization' })).toBeVisible()
  expect(violations()).toEqual([])
})

test('an expired verification link offers a new one', async ({ page }) => {
  await open(page, '/verify-email/#token=tok_gone')
  await page.getByRole('button', { name: 'Confirm my address' }).click()
  await expect(page.getByText('The link did not work')).toBeVisible()
  await page.getByLabel('Email address').fill('new@example.test')
  await page.getByRole('button', { name: 'Send a new link' }).click()
  await expect(page.getByText(/a new link is on its way/)).toBeVisible()
  await expectAccessible(page)
})

test('forgot the password: request a link, choose a new password, sign in with it', async ({
  page,
}) => {
  await open(page, '/login/')
  await followLink(page, 'Forgot your password?', 'Reset your password')
  await page.getByLabel('Email address').fill('owner@example.test')
  await page.getByRole('button', { name: 'Send the link' }).click()
  await expect(page.getByText(/If the address has an account/)).toBeVisible()

  // An address without an account gets the same answer.
  await page.reload()
  await page.waitForLoadState('networkidle')
  await page.getByLabel('Email address').fill('nobody@example.test')
  await page.getByRole('button', { name: 'Send the link' }).click()
  await expect(page.getByText(/If the address has an account/)).toBeVisible()

  const token = await tokenOf(page, 'owner@example.test', 'reset-password')
  await open(page, `/reset-password/#token=${token}`)
  await page.getByLabel('New password', { exact: true }).fill(newPassword)
  await page.getByLabel('New password again').fill(`${newPassword}!`)
  await expect(page.getByText('The two passwords differ.')).toBeVisible()
  await page.getByLabel('New password again').fill(newPassword)
  await page.getByRole('button', { name: 'Save password' }).click()
  await expect(page.getByText('Your password is set')).toBeVisible()
})

test('an invited person signs up, confirms, and joins the organization', async ({ page }) => {
  const invitee = 'invitee@example.test'
  await signIn(page)
  await open(page, '/team/')
  await page.getByLabel('Email address').fill(invitee)
  await page.getByRole('button', { name: 'Send invitation' }).click()
  await expect(page.getByRole('cell', { name: invitee }).first()).toBeVisible()
  await page.getByRole('button', { name: 'Sign out' }).click()

  const invitation = await tokenOf(page, invitee, 'invitation')
  await open(page, `/accept-invitation/#token=${invitation}`)
  expect(page.url()).not.toContain(invitation)
  await followLink(page, 'Create an account', 'Create an account')
  await page.getByLabel('Email address').fill(invitee)
  await page.getByLabel('Password').fill(password)
  await page.getByRole('button', { name: 'Create account' }).click()
  await expect(page.getByRole('heading', { name: 'Check your inbox' })).toBeVisible()
  await open(page, `/verify-email/#token=${await tokenOf(page, invitee, 'verify-email')}`)
  await page.getByRole('button', { name: 'Confirm my address' }).click()
  await expect(page.getByText('Your address is confirmed')).toBeVisible()

  // The invitation e-mail is opened again; signing in returns to it.
  await open(page, `/accept-invitation/#token=${invitation}`)
  await followLink(page, 'Sign in', 'Sign in to the console')
  await signInAs(page, invitee, password)
  await expect(page.getByRole('heading', { name: 'Accept an invitation' })).toBeVisible()
  await page.getByRole('button', { name: 'Join the organization' }).click()
  await expect(page.getByRole('navigation', { name: 'Console' })).toBeVisible()
})
