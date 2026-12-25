import { expect, test } from '@playwright/test'
import { password, resetMock, signIn, watchViolations } from './helpers'

test.beforeEach(async ({ page }) => {
  await resetMock(page)
})

test('the page is served with the strict CSP, Trusted Types and no unsafe directives', async ({
  page,
}) => {
  const response = await page.goto('/login/')
  const csp = response?.headers()['content-security-policy'] ?? ''
  expect(csp).toContain("default-src 'none'")
  expect(csp).toContain("require-trusted-types-for 'script'")
  expect(csp).toContain("frame-ancestors 'none'")
  expect(csp).not.toContain('unsafe-inline')
  expect(csp).not.toContain('unsafe-eval')
  expect(csp).toMatch(/script-src 'self'( 'sha256-[A-Za-z0-9+/=]+')+/)
  expect(response?.headers()['x-content-type-options']).toBe('nosniff')
})

// JavaScript is off so the DOM holds exactly the tags of the exported page, which
// the build signs. With it on, the router prefetches linked pages and webpack
// adds script tags without a hash that it removes again once they have loaded,
// so what the test sees depends on timing.
test.describe('the exported page', () => {
  test.use({ javaScriptEnabled: false })

  test('every script and stylesheet tag carries a Subresource Integrity hash', async ({ page }) => {
    await page.goto('/login/')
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

test('a session lives in an HttpOnly cookie only: nothing in storage, nothing readable by scripts', async ({
  page,
  context,
}) => {
  await signIn(page)
  const cookies = await context.cookies()
  const session = cookies.find((c) => c.name === '__Host-concord_session')
  expect(session).toBeDefined()
  expect(session?.httpOnly).toBe(true)
  expect(session?.secure).toBe(true)
  const visible = await page.evaluate(() => ({
    cookie: document.cookie,
    local: Object.keys(localStorage),
    session: Object.keys(sessionStorage),
  }))
  expect(visible.cookie).not.toContain('concord_session')
  expect(visible.local).toEqual([])
  expect(visible.session).toEqual([])
})

test('unsafe requests carry the CSRF token: the mock refuses them otherwise', async ({ page }) => {
  await signIn(page)
  const refused = await page.evaluate(async () => {
    const response = await fetch('/console/v1/logout', {
      method: 'POST',
      credentials: 'same-origin',
    })
    return response.status
  })
  expect(refused).toBe(403)
  await page.getByRole('button', { name: 'Sign out' }).click()
  await expect(page).toHaveURL(/\/login\/$/)
})

test('a passkey can be added and then used to sign in (virtual authenticator)', async ({
  page,
  context,
}) => {
  const violations = watchViolations(page)
  const cdp = await context.newCDPSession(page)
  await cdp.send('WebAuthn.enable')
  await cdp.send('WebAuthn.addVirtualAuthenticator', {
    options: {
      protocol: 'ctap2',
      transport: 'internal',
      hasResidentKey: true,
      hasUserVerification: true,
      isUserVerified: true,
      automaticPresenceSimulation: true,
    },
  })
  await signIn(page)
  await page.goto('/security/')
  await page.getByLabel('Current password').fill(password)
  await page.getByLabel('Name for the new passkey').fill('Laptop')
  await page.getByRole('button', { name: 'Add a passkey' }).click()
  await expect(page.getByText('Recovery codes: save them now')).toBeVisible()
  await expect(page.getByRole('cell', { name: 'Laptop', exact: true })).toBeVisible()
  await page.getByRole('button', { name: 'Sign out' }).click()
  await expect(page).toHaveURL(/\/login\/$/)
  await page.getByRole('button', { name: 'Sign in with a passkey' }).click()
  await expect(page.getByRole('navigation', { name: 'Console' })).toBeVisible()
  expect(violations()).toEqual([])
})

test('a session-less browser cannot read the console, and an expired session returns to sign-in', async ({
  page,
  context,
}) => {
  await signIn(page)
  await context.clearCookies()
  await page.goto('/keys/')
  await expect(page).toHaveURL(/\/login\/$/)
})

test('the service worker caches static assets and never API responses or mail', async ({
  page,
}) => {
  await signIn(page)
  await page.goto('/domains/')
  await page.evaluate(() => navigator.serviceWorker.ready)
  await page.reload()
  await page.goto('/webmail/')
  const cached = await page.evaluate(async () => {
    const urls: string[] = []
    for (const name of await caches.keys())
      for (const request of await (await caches.open(name)).keys())
        urls.push(new URL(request.url).pathname)
    return urls
  })
  expect(cached.length).toBeGreaterThan(0)
  for (const url of cached) expect(url).toMatch(/^\/(_next\/static|icons)\//)
})
