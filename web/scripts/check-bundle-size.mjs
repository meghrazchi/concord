// Measures the JavaScript a browser downloads to open the first page (the
// sign-in page, then the overview) from the static export, gzipped, and
// fails when it is over the ADR-007 budget (150 KB gzipped, addendum
// 2026-12-16) or grew past the recorded baseline in web/size-baseline.json,
// so the number cannot get worse unnoticed even under the budget.
import { gzipSync } from 'node:zlib'
import { readFileSync } from 'node:fs'
import { join } from 'node:path'

const ADR_LIMIT_BYTES = 150 * 1024
const outDir = new URL('../out/', import.meta.url).pathname
const baselinePath = new URL('../size-baseline.json', import.meta.url).pathname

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

// A webpack module that two of a page's scripts both define is downloaded
// twice (next.config.mjs, consoleShared): the size grows with nothing gained.
const moduleDefinition = /[{,](\d{2,6}):(?:\([a-z](?:,[a-z]){0,2}\)|[a-z])=>/g

function duplicatedModules({ files }) {
  const definedIn = new Map()
  for (const { url } of files) {
    const source = readFileSync(join(outDir, url.split('?')[0]), 'utf8')
    for (const [, id] of source.matchAll(moduleDefinition))
      definedIn.set(id, [...(definedIn.get(id) ?? []), url])
  }
  return [...definedIn].filter(([, urls]) => urls.length > 1)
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

if (overAdr) {
  console.error('FAIL: over the ADR-007 budget.')
  process.exit(1)
}
for (const result of results) {
  const duplicated = duplicatedModules(result)
  if (duplicated.length > 0) {
    console.error(
      `FAIL: /${result.page} downloads ${String(duplicated.length)} modules twice: ${duplicated.map(([id, urls]) => `${id} in ${urls.join(' and ')}`).join('; ')}`,
    )
    process.exit(1)
  }
}
const baseline = JSON.parse(readFileSync(baselinePath, 'utf8'))
if (worst > baseline.entryGzipBytes + baseline.growthAllowanceBytes) {
  console.error(
    `FAIL: entry JavaScript grew past the recorded baseline (${kb(baseline.entryGzipBytes)} KB + ${kb(baseline.growthAllowanceBytes)} KB allowance).`,
  )
  process.exit(1)
}
