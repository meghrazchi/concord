import { expect, test } from '@playwright/test'
import { resetMock, signIn, watchViolations } from './helpers'

test.beforeEach(async ({ page }) => {
  await resetMock(page)
})

test('the page is served with the strict CSP, Trusted Types and no unsafe directives', async ({
  page,
}) => {
  const response = await page.goto('/')
  const csp = response?.headers()['content-security-policy'] ?? ''
  expect(csp).toContain("default-src 'none'")
  expect(csp).toContain("require-trusted-types-for 'script'")
  expect(csp).toContain('trusted-types nextjs#bundler;')
  expect(csp).toContain("frame-ancestors 'none'")
  expect(csp).toContain("connect-src 'self'")
  expect(csp).not.toContain('unsafe-inline')
  expect(csp).not.toContain('unsafe-eval')
  expect(csp).not.toMatch(/https?:\/\//)
  expect(csp).toMatch(/script-src 'self'( 'sha256-[A-Za-z0-9+/=]+')+/)
  expect(response?.headers()['x-content-type-options']).toBe('nosniff')
  expect(response?.headers()['x-frame-options']).toBe('DENY')
  expect(response?.headers()['referrer-policy']).toBe('no-referrer')
})

// JavaScript is off so the DOM holds exactly the tags of the exported page, which
// the build signs. With it on, the router prefetches linked pages and webpack
// adds script tags without a hash that it removes again once they have loaded,
// so what the test sees depends on timing.
test.describe('the exported page', () => {
  test.use({ javaScriptEnabled: false })

  test('every script and stylesheet tag carries a Subresource Integrity hash', async ({ page }) => {
    await page.goto('/tenants/')
    const tags = page.locator('script[src], link[rel=stylesheet]')
    expect(await tags.count()).toBeGreaterThan(0)
    const missing = await tags.evaluateAll((elements) =>
      elements
        .filter((el) => !el.hasAttribute('integrity'))
        .map((el) => `${el.tagName} ${el.getAttribute('src') ?? el.getAttribute('href') ?? ''}`),
    )
    expect(missing).toEqual([])
  })
})

test('the console loads nothing third-party', async ({ page }) => {
  const origins = new Set<string>()
  page.on('request', (request) => origins.add(new URL(request.url()).origin))
  await signIn(page, 'admin', '/tenants/')
  expect([...origins]).toEqual(['http://localhost:4273'])
})

test('text written by a tenant is shown as plain text, never as markup', async ({ page }) => {
  const violations = watchViolations(page)
  let dialog = false
  page.on('dialog', async (d) => {
    dialog = true
    await d.dismiss()
  })
  await signIn(page, 'abuse', '/disputes/')
  await page.getByRole('button', { name: 'Review the dispute of example.com' }).click()
  const detail = page.getByRole('region', { name: 'Dispute dsp_1' })
  await expect(detail).toContainText('<img src=x onerror=alert(1)>')
  await expect(detail).toContainText('<script>alert(2)</script>')
  await expect(detail.locator('img, script')).toHaveCount(0)
  expect(dialog).toBe(false)
  expect(violations()).toEqual([])
})

test('the console has no way to make a script from text: no eval, no inline handlers', async ({
  page,
}) => {
  await signIn(page, 'admin', '/tenants/')
  const inlineHandlers = await page.evaluate(
    () =>
      [...document.querySelectorAll('*')].filter((el) =>
        el.getAttributeNames().some((name) => name.startsWith('on')),
      ).length,
  )
  expect(inlineHandlers).toBe(0)
})
