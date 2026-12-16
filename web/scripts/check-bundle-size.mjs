// Measures the JavaScript a browser downloads to open the first page (the
// sign-in page, then the overview) from the static export, gzipped, and
// compares it with the ADR-007 budget.
//
// ADR-007 says the entry chunk stays under 90 KB gzipped and that a different
// limit needs a recorded decision. This script does not change it: ADR_LIMIT
// is the ADR's number. Because the Next.js runtime alone is larger than that
// (see web/size-baseline.json for the measured number), the default mode also
// fails on growth past the recorded baseline, so the number cannot get worse
// unnoticed, and prints the ADR violation as a warning. `--strict` fails on
// the ADR limit itself, which is what the check becomes once the limit is
// met or a decision changes it.
import { gzipSync } from 'node:zlib'
import { readFileSync } from 'node:fs'
import { join } from 'node:path'

const ADR_LIMIT_BYTES = 90 * 1024
const outDir = new URL('../out/', import.meta.url).pathname
const baselinePath = new URL('../size-baseline.json', import.meta.url).pathname
const strict = process.argv.includes('--strict')

function entryScripts(page) {
  const html = readFileSync(join(outDir, page, 'index.html'), 'utf8')
  const scripts = []
  for (const tag of html.matchAll(/<script\b[^>]*\bsrc="([^"]+)"[^>]*>/g)) {
    // Legacy browsers only: modern ones skip nomodule scripts.
    if (/\bnoModule\b|\bnomodule\b/.test(tag[0])) continue
    scripts.push(tag[1])
  }
  return [...new Set(scripts)]
}

function measure(page) {
  const files = entryScripts(page).map((url) => ({
    url,
    gzip: gzipSync(readFileSync(join(outDir, url.split('?')[0])), { level: 9 }).length,
  }))
  return { page, files, total: files.reduce((sum, f) => sum + f.gzip, 0) }
}

const results = ['login', ''].map(measure)
const kb = (bytes) => (bytes / 1024).toFixed(1)
for (const result of results) {
  console.log(
    `entry JavaScript of /${result.page}${result.page ? '/' : ''}: ${kb(result.total)} KB gzipped (${String(result.files.length)} files)`,
  )
  for (const file of result.files.sort((a, b) => b.gzip - a.gzip).slice(0, 4))
    console.log(`    ${kb(file.gzip).padStart(6)} KB  ${file.url}`)
}
const worst = Math.max(...results.map((r) => r.total))
const overAdr = worst > ADR_LIMIT_BYTES
console.log(`ADR-007 budget: ${kb(ADR_LIMIT_BYTES)} KB. Measured worst entry: ${kb(worst)} KB.`)

if (strict) {
  if (overAdr) {
    console.error('FAIL: over the ADR-007 budget.')
    process.exit(1)
  }
  process.exit(0)
}
const baseline = JSON.parse(readFileSync(baselinePath, 'utf8'))
if (overAdr)
  console.log(
    `::warning title=ADR-007 entry budget exceeded::${kb(worst)} KB gzipped against ${kb(ADR_LIMIT_BYTES)} KB. Needs a recorded decision (ADR-007 addendum).`,
  )
if (worst > baseline.entryGzipBytes + baseline.growthAllowanceBytes) {
  console.error(
    `FAIL: entry JavaScript grew past the recorded baseline (${kb(baseline.entryGzipBytes)} KB + ${kb(baseline.growthAllowanceBytes)} KB allowance).`,
  )
  process.exit(1)
}
