import AxeBuilder from '@axe-core/playwright'
import { type Page, expect } from '@playwright/test'

export const password = 'correct horse battery'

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

export async function signIn(page: Page, email = 'owner@example.test'): Promise<void> {
  await page.goto('/login/')
  await page.getByLabel('Email address').fill(email)
  await page.getByLabel('Password').fill(password)
  await page.getByRole('button', { name: 'Sign in', exact: true }).click()
  await expect(page.getByRole('navigation', { name: 'Console' })).toBeVisible()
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
