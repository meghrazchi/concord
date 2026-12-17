// Runs Lighthouse (headless Chrome) against the static export served by the
// fake origin of the end-to-end tests, on the first page, and enforces the
// ADR-007 exit criterion: performance at least 95. One run on a shared CI
// runner varies by more than ten points, so each page is measured `runs`
// times and the median score is checked, as Lighthouse's own guidance on
// variability recommends. Set CHROME_PATH to use a specific Chrome;
// otherwise chrome-launcher finds an installed one.
import { spawn } from 'node:child_process'
import { launch } from 'chrome-launcher'
import lighthouse from 'lighthouse'

const port = 4180
const minimum = Number(process.env.LIGHTHOUSE_MIN_PERFORMANCE ?? 95)
const runs = Number(process.env.LIGHTHOUSE_RUNS ?? 3)
const server = spawn('node', ['e2e/mock-server.mjs'], {
  env: { ...process.env, PORT: String(port) },
  stdio: 'ignore',
})
await new Promise((resolve) => setTimeout(resolve, 1500))
const chrome = await launch({ chromeFlags: ['--headless=new', '--no-sandbox'] })
let failed = false
try {
  for (const path of ['/login/']) {
    const measured = []
    for (let run = 0; run < runs; run++) {
      const result = await lighthouse(`http://localhost:${String(port)}${path}`, {
        port: chrome.port,
        output: 'json',
        logLevel: 'error',
        onlyCategories: ['performance', 'accessibility', 'best-practices'],
      })
      measured.push(
        Object.fromEntries(
          Object.entries(result?.lhr.categories ?? {}).map(([id, category]) => [
            id,
            Math.round((category.score ?? 0) * 100),
          ]),
        ),
      )
    }
    const median = (id) => {
      const sorted = measured.map((m) => m[id] ?? 0).sort((a, b) => a - b)
      return sorted[Math.floor(sorted.length / 2)]
    }
    const scores = Object.fromEntries(Object.keys(measured[0] ?? {}).map((id) => [id, median(id)]))
    console.log(`lighthouse ${path} runs`, JSON.stringify(measured.map((m) => m.performance)))
    console.log(`lighthouse ${path} median`, JSON.stringify(scores))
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
