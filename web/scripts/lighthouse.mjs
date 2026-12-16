// Runs Lighthouse (headless Chrome) against the static export served by the
// fake origin of the end-to-end tests, on the first page, and enforces the
// ADR-007 exit criterion: performance at least 95. Set CHROME_PATH to use a
// specific Chrome; otherwise chrome-launcher finds an installed one.
import { spawn } from 'node:child_process'
import { launch } from 'chrome-launcher'
import lighthouse from 'lighthouse'

const port = 4180
const minimum = Number(process.env.LIGHTHOUSE_MIN_PERFORMANCE ?? 95)
const server = spawn('node', ['e2e/mock-server.mjs'], {
  env: { ...process.env, PORT: String(port) },
  stdio: 'ignore',
})
await new Promise((resolve) => setTimeout(resolve, 1500))
const chrome = await launch({ chromeFlags: ['--headless=new', '--no-sandbox'] })
let failed = false
try {
  for (const path of ['/login/']) {
    const result = await lighthouse(`http://localhost:${String(port)}${path}`, {
      port: chrome.port,
      output: 'json',
      logLevel: 'error',
      onlyCategories: ['performance', 'accessibility', 'best-practices'],
    })
    const scores = Object.fromEntries(
      Object.entries(result?.lhr.categories ?? {}).map(([id, category]) => [
        id,
        Math.round((category.score ?? 0) * 100),
      ]),
    )
    console.log(`lighthouse ${path}`, JSON.stringify(scores))
    if ((scores.performance ?? 0) < minimum) failed = true
  }
} finally {
  await chrome.kill()
  server.kill()
}
if (failed) {
  console.error(`FAIL: performance below ${String(minimum)}`)
  process.exit(1)
}
