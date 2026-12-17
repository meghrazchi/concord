import { readFileSync } from 'node:fs'
import { join } from 'node:path'
import { describe, expect, it } from 'vitest'
import { menu, visibleMenus } from '@/lib/menu'
import type { MenuView, StaffRole } from '@/lib/types'

// ADR-026 addendum, "Menus by staff role". `admin` has all.
const adrMenusByRole: Record<StaffRole, string[]> = {
  admin: menu.map((item) => item.id),
  sre: ['dashboard', 'ip_pools', 'platform_defaults', 'audit'],
  abuse: ['abuse_cases', 'signup_review', 'tenants', 'domains_disputes'],
  support: ['tenants', 'staff_access'],
}

const everyMenu: MenuView[] = menu.map((item) => ({ id: item.id, backing: 'full' }))

describe('the menus of the staff console', () => {
  it.each(Object.entries(adrMenusByRole))('shows the %s role what the ADR lists', (role, ids) => {
    const shown = visibleMenus(role as StaffRole, everyMenu).map((item) => item.id)
    expect(shown.sort()).toEqual([...ids].sort())
  })

  it('shows a menu only when the session lists it too', () => {
    const shown = visibleMenus('admin', [{ id: 'tenants', backing: 'partial' }])
    expect(shown.map((item) => item.id)).toEqual(['tenants'])
    expect(shown[0]?.backing).toBe('partial')
  })

  it('ignores a menu it does not know and shows nothing for no menus', () => {
    expect(visibleMenus('admin', [{ id: 'brand_new', backing: 'full' }])).toEqual([])
    expect(visibleMenus('admin', [])).toEqual([])
  })

  it('gives every menu a distinct page', () => {
    const hrefs = menu.map((item) => item.href)
    expect(new Set(hrefs).size).toBe(hrefs.length)
    for (const href of hrefs) expect(href).toMatch(/^\/([a-z-]+\/)?$/)
  })
})

// The console's copy of the menu table must not drift from the backend's.
describe('the menu table against the backend (internal/staffapi/routes.go)', () => {
  const source = readFileSync(join(process.cwd(), '../internal/staffapi/routes.go'), 'utf8')
  const roleName: Record<string, StaffRole> = {
    RoleAdmin: 'admin',
    RoleSRE: 'sre',
    RoleAbuse: 'abuse',
    RoleSupport: 'support',
  }
  const backend = [
    ...source.matchAll(/\{ID: "(\w+)", Backing: \w+, roles: \[\]staff\.Role\{([^}]*)\}\}/g),
  ].map((match) => ({
    id: match[1] ?? '',
    roles: (match[2] ?? '')
      .split(',')
      .map((name) => roleName[name.trim().replace('staff.', '')])
      .filter((role): role is StaffRole => role !== undefined)
      .sort(),
  }))

  it('lists the same menus with the same roles', () => {
    expect(backend.length).toBeGreaterThan(0)
    expect(backend.map((m) => m.id).sort()).toEqual(menu.map((m) => m.id).sort())
    for (const entry of backend) {
      const mine = menu.find((item) => item.id === entry.id)
      expect([...(mine?.roles ?? [])].sort()).toEqual(entry.roles)
    }
  })
})
