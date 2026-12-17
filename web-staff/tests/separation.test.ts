import { readFileSync, readdirSync, statSync } from 'node:fs'
import { join } from 'node:path'
import { describe, expect, it } from 'vitest'

// ADR-007 and ADR-026 addenda: the staff console is a separate static export on
// its own origin, and its code never ships in the customer console's bundle.
function sourceFiles(dir: string): string[] {
  return readdirSync(dir).flatMap((name) => {
    const path = join(dir, name)
    return statSync(path).isDirectory()
      ? sourceFiles(path)
      : /\.(tsx?|mjs)$/.test(name)
        ? [path]
        : []
  })
}

const textOf = (dir: string) =>
  sourceFiles(dir).map((file) => ({ file, text: readFileSync(file, 'utf8') }))

describe('the two consoles stay apart', () => {
  it('the staff console talks only to /admin/v1 and imports nothing from the customer console', () => {
    for (const { file, text } of textOf(join(process.cwd(), 'src'))) {
      expect(text, file).not.toMatch(/['"`]\/(console\/v1|v1|jmap)\b/)
      expect(text, file).not.toMatch(/from ['"][./]*\/web\//)
      expect(text, file).not.toMatch(/from ['"]\.\.\/\.\.\/web/)
    }
  })

  it('the customer console contains no staff API path and no import of the staff console', () => {
    for (const { file, text } of textOf(join(process.cwd(), '../web/src'))) {
      expect(text, file).not.toContain('/admin/v1')
      expect(text, file).not.toContain('web-staff')
    }
  })
})
