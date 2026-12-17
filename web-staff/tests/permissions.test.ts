import { readFileSync, readdirSync, statSync } from 'node:fs'
import { join } from 'node:path'
import { describe, expect, it } from 'vitest'

// A permission the console checks must exist in the backend, or its button
// would never show (or, worse, show for the wrong role).
function sourceFiles(dir: string): string[] {
  return readdirSync(dir).flatMap((name) => {
    const path = join(dir, name)
    return statSync(path).isDirectory() ? sourceFiles(path) : /\.tsx?$/.test(name) ? [path] : []
  })
}

describe('permissions used by the console', () => {
  const roleSource = readFileSync(join(process.cwd(), '../internal/staff/role.go'), 'utf8')
  const backend = new Set(
    [...roleSource.matchAll(/Permission = "(admin:[\w.]+)"/g)].map((m) => m[1]),
  )

  it('are all permissions of internal/staff/role.go', () => {
    expect(backend.size).toBeGreaterThan(5)
    const used = new Set<string>()
    for (const file of sourceFiles(join(process.cwd(), 'src'))) {
      for (const match of readFileSync(file, 'utf8').matchAll(/'(admin:[\w.]+)'/g)) {
        if (match[1]) used.add(match[1])
      }
    }
    expect(used.size).toBeGreaterThan(5)
    expect([...used].filter((permission) => !backend.has(permission))).toEqual([])
  })
})
