import { type Page, expect, test } from '@playwright/test'
import {
  fillJustification,
  openOrganization,
  reason,
  recordedWrites,
  region,
  resetMock,
  signIn,
  ticket,
  watchViolations,
} from './helpers'

test.beforeEach(async ({ page }) => {
  await resetMock(page)
})

async function lastWrite(page: Page) {
  const { writes } = await recordedWrites(page)
  const last = writes.at(-1)
  if (!last) throw new Error('no write was recorded')
  return last
}

test.describe('every write: the reason, the ticket and a confirmation step', () => {
  test('nothing is sent until the confirmation step is confirmed, and the reason is checked first', async ({
    page,
  }) => {
    await signIn(page, 'admin', '/tenants/')
    await openOrganization(page)
    const lifecycle = region(page, 'Suspend, resume and plan')
    await lifecycle.getByLabel('Action').selectOption('resume')
    // A reason with a character the API refuses (an email address): stopped before the confirmation.
    await fillJustification(lifecycle, 'Mail ada@example.test about it', ticket)
    await lifecycle.getByRole('button', { name: 'Review: resume' }).click()
    await expect(lifecycle.getByRole('alert')).toContainText('The reason is required')
    await fillJustification(lifecycle)
    await lifecycle.getByRole('button', { name: 'Review: resume' }).click()
    const confirm = lifecycle.getByRole('region', { name: 'Confirm: this is what will change' })
    await expect(confirm).toBeVisible()
    await expect(confirm).toContainText('Organization')
    await expect(confirm).toContainText('org_1')
    await expect(confirm).toContainText(reason)
    await expect(confirm).toContainText(ticket)
    expect((await recordedWrites(page)).writes).toEqual([])
    // Back returns to the form with what was typed.
    await confirm.getByRole('button', { name: 'Back' }).click()
    await expect(lifecycle.getByLabel('Reason')).toHaveValue(reason)
    await lifecycle.getByRole('button', { name: 'Review: resume' }).click()
    await lifecycle.getByRole('button', { name: 'Confirm: resume' }).click()
    await expect(lifecycle.getByText('Done: resume for org_1.')).toBeVisible()
    const write = await lastWrite(page)
    expect(write).toMatchObject({
      path: '/organizations/org_1/resume',
      method: 'POST',
      body: { reason, ticket },
    })
  })

  test('a plan name the catalog refuses is stopped before the confirmation', async ({ page }) => {
    await signIn(page, 'admin', '/tenants/')
    await openOrganization(page)
    const lifecycle = region(page, 'Suspend, resume and plan')
    await lifecycle.getByLabel('Action').selectOption('plan')
    await lifecycle.getByLabel('Plan').fill('not a plan!')
    await fillJustification(lifecycle)
    await lifecycle.getByRole('button', { name: 'Review: change plan' }).click()
    await expect(lifecycle.getByRole('alert')).toContainText('A plan name is lower-case')
  })
})

test('a session that ends during the confirmation sends nothing and returns to the signed-out screen', async ({
  page,
}) => {
  await signIn(page, 'admin', '/tenants/')
  await openOrganization(page)
  const lifecycle = region(page, 'Suspend, resume and plan')
  await lifecycle.getByLabel('Action').selectOption('resume')
  await fillJustification(lifecycle)
  await lifecycle.getByRole('button', { name: 'Review: resume' }).click()
  await page.request.post('/__mock/expire')
  await lifecycle.getByRole('button', { name: 'Confirm: resume' }).click()
  await expect(page.getByRole('heading', { name: 'You are signed out' })).toBeVisible()
  expect((await recordedWrites(page)).writes).toEqual([])
})

test('suspend needs the organization ID typed, then sends the code', async ({ page }) => {
  await signIn(page, 'abuse', '/tenants/')
  await openOrganization(page)
  const lifecycle = region(page, 'Suspend, resume and plan')
  await lifecycle.getByLabel('Suspension code').selectOption('legal')
  await fillJustification(lifecycle)
  await lifecycle.getByRole('button', { name: 'Review: suspend' }).click()
  const apply = lifecycle.getByRole('button', { name: 'Suspend organization' })
  await expect(apply).toBeDisabled()
  await lifecycle.getByLabel('Type org_1 to confirm').fill('org_2')
  await expect(apply).toBeDisabled()
  await lifecycle.getByLabel('Type org_1 to confirm').fill('org_1')
  await expect(apply).toBeEnabled()
  await apply.click()
  await expect(lifecycle.getByText('Done: suspend for org_1.')).toBeVisible()
  await expect(lifecycle.getByText('Organization org_1: suspended, plan growth')).toBeVisible()
  expect(await lastWrite(page)).toMatchObject({
    path: '/organizations/org_1/suspend',
    body: { code: 'legal', reason, ticket },
  })
})

test('plan change and restore', async ({ page }) => {
  await signIn(page, 'admin', '/tenants/')
  await openOrganization(page)
  const lifecycle = region(page, 'Suspend, resume and plan')
  await lifecycle.getByLabel('Action').selectOption('plan')
  await lifecycle.getByLabel('Plan').fill('scale')
  await fillJustification(lifecycle)
  await lifecycle.getByRole('button', { name: 'Review: change plan' }).click()
  await expect(lifecycle.getByText('New plan')).toBeVisible()
  await lifecycle.getByRole('button', { name: 'Confirm: change plan' }).click()
  await expect(lifecycle.getByText('Organization org_1: not suspended, plan scale')).toBeVisible()
  expect(await lastWrite(page)).toMatchObject({
    path: '/organizations/org_1/plan',
    body: { plan: 'scale', reason, ticket },
  })
  await lifecycle.getByRole('button', { name: 'Make another change' }).click()
  await lifecycle.getByLabel('Action').selectOption('restore')
  await fillJustification(lifecycle)
  await lifecycle.getByRole('button', { name: 'Review: restore from pending deletion' }).click()
  await lifecycle.getByRole('button', { name: /^Confirm: restore/ }).click()
  expect(await lastWrite(page)).toMatchObject({ path: '/organizations/org_1/restore' })
})

test('a setting override takes a typed value, an expiry, a reason and a ticket; it can be cleared', async ({
  page,
}) => {
  await signIn(page, 'admin', '/tenants/')
  await openOrganization(page)
  await expect(page.getByRole('table', { name: /Settings of org_1/ })).toBeVisible()
  await page.getByRole('button', { name: 'Override sending.daily_quota' }).click()
  const form = region(page, 'Override sending.daily_quota')
  await form.getByLabel('Override value').fill('9000')
  await fillJustification(form)
  await form.getByRole('button', { name: 'Review override' }).click()
  // The range of the catalog is checked before the confirmation.
  await expect(form.getByRole('alert')).toContainText('The largest value is 5000')
  await form.getByLabel('Override value').fill('2500')
  await form.getByLabel('Expires (UTC, optional)').fill('2027-01-31T00:00')
  await form.getByRole('button', { name: 'Review override' }).click()
  await expect(form).toContainText('Value now')
  await expect(form).toContainText('1000')
  await expect(form).toContainText('2500')
  await expect(form).toContainText('2027-01-31T00:00:00Z')
  await form.getByRole('button', { name: 'Apply override' }).click()
  await expect(form.getByText('The override of sending.daily_quota is set.')).toBeVisible()
  expect(await lastWrite(page)).toMatchObject({
    path: '/organizations/org_1/settings/sending.daily_quota/override',
    method: 'PUT',
    body: { value: 2500, reason, ticket, expires_at: '2027-01-31T00:00:00Z' },
  })
  await expect(
    page.getByRole('row', { name: /sending\.daily_quota.*override/ }).getByText(reason),
  ).toBeVisible()

  await page.getByRole('button', { name: 'Clear the override of sending.daily_quota' }).click()
  const clear = region(page, 'Clear the override of sending.daily_quota')
  await fillJustification(clear)
  await clear.getByRole('button', { name: 'Review' }).click()
  await clear.getByRole('button', { name: 'Clear override' }).click()
  await expect(clear.getByText('The override of sending.daily_quota is cleared.')).toBeVisible()
  expect(await lastWrite(page)).toMatchObject({
    path: '/organizations/org_1/settings/sending.daily_quota/override/clear',
    body: { reason, ticket },
  })
})

test('a boolean setting is chosen, not typed', async ({ page }) => {
  await signIn(page, 'admin', '/tenants/')
  await openOrganization(page)
  await page.getByRole('button', { name: 'Override sending.mcp_enabled' }).click()
  const form = region(page, 'Override sending.mcp_enabled')
  await form.getByLabel('Override value').selectOption('false')
  await fillJustification(form)
  await form.getByRole('button', { name: 'Review override' }).click()
  await form.getByRole('button', { name: 'Apply override' }).click()
  expect(await lastWrite(page)).toMatchObject({ body: { value: false, reason, ticket } })
})

test('a platform value: typed key confirmation, a null value removes it', async ({ page }) => {
  await signIn(page, 'admin', '/platform-defaults/')
  await expect(page.getByText('The list of platform values is not available yet')).toBeVisible()
  const form = region(page, 'Set a platform value')
  await form.getByLabel('Setting key').fill('sending.daily_quota')
  await form.getByLabel('Value', { exact: true }).fill('800')
  await fillJustification(form)
  await form.getByRole('button', { name: 'Review change' }).click()
  await expect(form).toContainText('every organization without a value of its own')
  await form.getByLabel(/Type sending.daily_quota to confirm/).fill('sending.daily_quota')
  await form.getByRole('button', { name: 'Set platform value' }).click()
  await expect(form.getByText('sending.daily_quota = 800 (a platform value is set).')).toBeVisible()
  expect(await lastWrite(page)).toMatchObject({
    path: '/platform/settings/sending.daily_quota',
    method: 'PUT',
    body: { value: 800, reason, ticket },
  })
  await form.getByRole('button', { name: 'Make another change' }).click()
  await form.getByLabel('Setting key').fill('sending.daily_quota')
  await form.getByLabel('Value type').selectOption('remove')
  await fillJustification(form)
  await form.getByRole('button', { name: 'Review change' }).click()
  await expect(form).toContainText('removed (catalog default)')
  await form.getByLabel(/to confirm/).fill('sending.daily_quota')
  await form.getByRole('button', { name: 'Set platform value' }).click()
  expect(await lastWrite(page)).toMatchObject({ body: { value: null } })
})

test('credits: the ledger, a grant, and a reversal that needs the entry ID typed', async ({
  page,
}) => {
  await signIn(page, 'admin', '/tenants/')
  await openOrganization(page)
  const credits = region(page, 'Credits')
  await expect(credits).toContainText('Balance: $25.00')
  await expect(credits.getByRole('row', { name: /cre_gift1.*gift.*\$25\.00/ })).toBeVisible()

  const grant = region(page, 'Grant a gift credit')
  await grant.getByLabel('Amount (smallest currency unit)').fill('12.50')
  await fillJustification(grant, 'Goodwill after an outage', 'SUP-77')
  await grant.getByRole('button', { name: 'Review grant' }).click()
  await expect(grant.getByRole('alert')).toContainText('positive whole number')
  await grant.getByLabel('Amount (smallest currency unit)').fill('1250')
  await grant.getByRole('button', { name: 'Review grant' }).click()
  await expect(grant).toContainText('$12.50 (1250 usd)')
  await grant.getByRole('button', { name: 'Grant credit' }).click()
  await expect(credits).toContainText('Balance: $37.50')
  const granted = await lastWrite(page)
  expect(granted).toMatchObject({
    path: '/organizations/org_1/credits/grants',
    body: { amount: 1250, reason: 'Goodwill after an outage', ticket: 'SUP-77' },
  })
  expect(String(granted.body.idempotency_key)).toMatch(/^staff-[0-9a-f-]{36}$/)

  await credits.getByRole('button', { name: 'Reverse entry cre_gift1' }).click()
  const reverse = region(page, 'Reverse cre_gift1')
  await fillJustification(reverse, 'Granted to the wrong organization', 'SUP-78')
  await reverse.getByRole('button', { name: 'Review reversal' }).click()
  const apply = reverse.getByRole('button', { name: 'Reverse entry' })
  await expect(apply).toBeDisabled()
  await reverse.getByLabel('Type cre_gift1 to confirm').fill('cre_gift1')
  await apply.click()
  await expect(credits).toContainText('Balance: $12.50')
  await expect(credits.getByRole('row', { name: /cre_gift1.*reversed/ })).toBeVisible()
  expect(await lastWrite(page)).toMatchObject({
    path: '/organizations/org_1/credits/cre_gift1/reverse',
    body: { reason: 'Granted to the wrong organization', ticket: 'SUP-78' },
  })
})

test('a dispute is reviewed, then rejected without a typed phrase or transferred with the domain typed', async ({
  page,
}) => {
  await signIn(page, 'abuse', '/disputes/')
  await expect(page.getByRole('table', { name: /Domain disputes/ })).toContainText('example.com')
  await expect(page.getByRole('table', { name: /Domain disputes/ })).not.toContainText(
    'old.example',
  )
  await page.getByRole('button', { name: 'Review the dispute of example.com' }).click()
  const detail = region(page, 'Dispute dsp_1')
  await expect(detail).toContainText("Opener's token at _concord")
  await expect(detail).toContainText('verified')
  await fillJustification(detail, 'Opener proved ownership', 'ABUSE-5')
  await detail.getByLabel('Decision').selectOption('transfer')
  await detail.getByRole('button', { name: 'Review decision' }).click()
  await expect(detail).toContainText('Transfer example.com to org_2')
  const transfer = detail.getByRole('button', { name: 'Transfer the domain' })
  await expect(transfer).toBeDisabled()
  await detail.getByLabel('Type example.com to confirm').fill('example.com')
  await transfer.click()
  await expect(detail.getByText('Dispute dsp_1 is decided.')).toBeVisible()
  expect(await lastWrite(page)).toMatchObject({
    path: '/domain-disputes/dsp_1/resolve',
    body: { decision: 'transfer', reason: 'Opener proved ownership', ticket: 'ABUSE-5' },
  })
  await expect(page.getByText('No dispute has this status.')).toBeVisible()
})

test('a dispute can be rejected', async ({ page }) => {
  await signIn(page, 'admin', '/disputes/')
  await page.getByRole('button', { name: 'Review the dispute of example.com' }).click()
  const detail = region(page, 'Dispute dsp_1')
  await fillJustification(detail, 'No evidence from the opener', 'ABUSE-6')
  await detail.getByRole('button', { name: 'Review decision' }).click()
  await detail.getByRole('button', { name: 'Reject the dispute' }).click()
  expect(await lastWrite(page)).toMatchObject({ body: { decision: 'reject' } })
  await page.getByLabel('Status').selectOption('rejected')
  await expect(page.getByRole('table', { name: /Domain disputes/ })).toContainText('old.example')
})

test('the billing sync is a dry run first, then applied after a reason, a ticket and a confirmation', async ({
  page,
}) => {
  const violations = watchViolations(page)
  await signIn(page, 'admin', '/plans/')
  await expect(page.getByText('Run the dry run first')).toBeVisible()
  await page.getByRole('button', { name: 'Run the dry run' }).click()
  await expect(page.getByRole('table', { name: 'Payment method differences' })).toContainText(
    'card and sepa_debit are not enabled',
  )
  await expect(page.getByRole('table', { name: 'Price differences' })).toContainText(
    'monthly amount',
  )
  expect((await lastWrite(page)).body).toEqual({ dry_run: true })
  const apply = region(page, 'Step 2: apply the sync')
  await fillJustification(apply, 'Align prices with the catalog', 'BILL-3')
  await apply.getByRole('button', { name: 'Review sync' }).click()
  await expect(apply).toContainText('Price differences')
  const confirm = apply.getByRole('button', { name: 'Apply the sync' })
  await expect(confirm).toBeDisabled()
  await apply.getByLabel('Type sync to confirm').fill('sync')
  await confirm.click()
  await expect(apply.getByText('Applied', { exact: true })).toBeVisible()
  expect(await lastWrite(page)).toMatchObject({
    path: '/billing/payment-methods/sync',
    body: { dry_run: false, reason: 'Align prices with the catalog', ticket: 'BILL-3' },
  })
  await page.getByRole('button', { name: 'Run the dry run' }).click()
  await expect(page.getByText('The dry run found no difference')).toBeVisible()
  expect(violations()).toEqual([])
})
