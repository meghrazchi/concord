import { existsSync, readFileSync } from 'node:fs'
import { join } from 'node:path'
import { describe, expect, it } from 'vitest'

// Guard of the failure class "the core mails a link to a console page that
// does not exist": every path the identity service puts in an e-mailed link
// must be a page of the console, outside the session-protected route group.
const identityDir = join(process.cwd(), '..', 'internal', 'core', 'identity')
const sources = ['service.go', 'members.go'].map((file) =>
  readFileSync(join(identityDir, file), 'utf8'),
)
const mailedPaths = [
  ...new Set(
    sources.flatMap((text) => [...text.matchAll(/s\.link\("(\/[^"]+)"/g)].map((m) => m[1] ?? '')),
  ),
]

describe('e-mailed console links', () => {
  it('finds the links the core sends', () => {
    expect(mailedPaths.length).toBeGreaterThanOrEqual(3)
  })

  it.each(mailedPaths)('%s is a page of the console', (path) => {
    expect(existsSync(join(process.cwd(), 'src', 'app', path, 'page.tsx'))).toBe(true)
  })
})
