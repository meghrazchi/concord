import AxeBuilder from '@axe-core/playwright'
import { type Locator, type Page, expect } from '@playwright/test'

export type Role = 'support' | 'abuse' | 'sre' | 'admin'

export const reason = 'Customer reported a stuck quota'
export const ticket = 'SUP-1234'

/** Collects Content-Security-Policy and Trusted Types violations of a page. */
export function watchViolations(page: Page): () => string[] {
  const found: string[] = []
  page.on('console', (message) => {
    const text = message.text()
    if (/Content Security Policy|Trusted Type|Refused to|violat/i.test(text)) found.push(text)
  })
  page.on('pageerror', (error) => found.push(`pageerror: ${error.message}`))
  return () => found
}

export async function resetMock(page: Page): Promise<void> {
  const response = await page.request.post('/__mock/reset')
  expect(response.status()).toBe(204)
}

/** Sets who the (fake) access proxy asserts; no role means it asserts nobody. */
export async function assertIdentity(page: Page, role?: Role): Promise<void> {
  const response = await page.request.post('/__mock/identity', { data: { role } })
  expect(response.status()).toBe(204)
}

/** Opens the console as a staff member the proxy vouches for and starts a session. */
export async function signIn(page: Page, role: Role = 'admin', path = '/'): Promise<void> {
  await assertIdentity(page, role)
  await page.goto(path)
  await page.getByRole('button', { name: 'Start a staff session' }).click()
  await expect(page.getByRole('navigation', { name: 'Staff console' })).toBeVisible()
}

export interface RecordedWrites {
  writes: { path: string; method: string; body: Record<string, unknown> }[]
  refused: number
}

export async function recordedWrites(page: Page): Promise<RecordedWrites> {
  return (await (await page.request.get('/__mock/writes')).json()) as RecordedWrites
}

/** WCAG 2.2 AA (and the levels below it) must have no violation. */
export async function expectAccessible(page: Page): Promise<void> {
  const results = await new AxeBuilder({ page })
    .withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa'])
    .analyze()
  const summary = results.violations.map(
    (v) => `${v.id}: ${v.help} (${v.nodes.map((n) => n.target.join(' ')).join(' | ')})`,
  )
  expect(summary).toEqual([])
}

export function region(page: Page, name: string | RegExp): Locator {
  return page.getByRole('region', { name })
}

export async function fillJustification(scope: Locator, why = reason, ref = ticket): Promise<void> {
  await scope.getByLabel('Reason').fill(why)
  await scope.getByLabel('Ticket').fill(ref)
}

export async function openOrganization(page: Page, id = 'org_1'): Promise<void> {
  await page.getByLabel('Organization ID').fill(id)
  await page.getByRole('button', { name: 'Open organization' }).click()
  await expect(page.getByRole('heading', { level: 2, name: id })).toBeVisible()
}
