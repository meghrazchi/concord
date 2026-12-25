import type { Backing, MenuView, StaffRole } from './types'

// The staff console's menus: the table of the ADR-026 addendum "the staff
// console's menus". The session endpoint says which menus a role sees and how
// much of each the Mail Core can serve; this table adds the label, the page and
// a second, independent copy of the role table, so a menu shows only when both
// agree. Hiding a menu is convenience; the Mail Core checks the role on every
// call.

export interface MenuItem {
  id: string
  label: string
  href: string
  /** What the menu will hold, shown when it has no backing yet. */
  purpose: string
  roles: readonly StaffRole[]
}

export const menu: readonly MenuItem[] = [
  {
    id: 'dashboard',
    label: 'Dashboard',
    href: '/',
    purpose: 'Platform health and queue sizes.',
    roles: ['admin', 'sre'],
  },
  {
    id: 'tenants',
    label: 'Tenants',
    href: '/tenants/',
    purpose:
      'A per-organization view: settings and overrides, credits, suspend and resume, the plan.',
    roles: ['admin', 'abuse', 'support'],
  },
  {
    id: 'signup_review',
    label: 'Signup review',
    href: '/signup-review/',
    purpose: 'The queue of signups that wait for approval.',
    roles: ['admin', 'abuse'],
  },
  {
    id: 'abuse_cases',
    label: 'Abuse cases',
    href: '/abuse-cases/',
    purpose: 'The abuse case queue.',
    roles: ['admin', 'abuse'],
  },
  {
    id: 'domains_disputes',
    label: 'Domains and disputes',
    href: '/disputes/',
    purpose: 'Domain disputes between organizations.',
    roles: ['admin', 'abuse'],
  },
  {
    id: 'ip_pools',
    label: 'IP pools and warmup',
    href: '/ip-pools/',
    purpose: 'The IP inventory, pools and warmup state.',
    roles: ['admin', 'sre'],
  },
  {
    id: 'plans_pricing',
    label: 'Plans and pricing',
    href: '/plans/',
    purpose: 'The plans and their Stripe prices.',
    roles: ['admin'],
  },
  {
    id: 'platform_defaults',
    label: 'Platform defaults',
    href: '/platform-defaults/',
    purpose: 'The platform values of the settings catalog.',
    roles: ['admin', 'sre'],
  },
  {
    id: 'staff_access',
    label: 'Staff and access grants',
    href: '/staff-access/',
    purpose: 'Platform staff and time-boxed, audited access grants.',
    roles: ['admin', 'support'],
  },
  {
    id: 'audit',
    label: 'Audit',
    href: '/audit/',
    purpose: 'The audit log, staff actions first.',
    roles: ['admin', 'sre'],
  },
]

export interface VisibleMenu extends MenuItem {
  backing: Backing
}

/**
 * The menus to show: those the session lists, for a role the table allows.
 * A menu the console does not know is ignored, never shown half-built.
 */
export function visibleMenus(role: StaffRole, sessionMenus: readonly MenuView[]): VisibleMenu[] {
  const result: VisibleMenu[] = []
  for (const item of menu) {
    const listed = sessionMenus.find((m) => m.id === item.id)
    if (listed && item.roles.includes(role)) result.push({ ...item, backing: listed.backing })
  }
  return result
}

export function menuById(id: string): MenuItem {
  const item = menu.find((m) => m.id === id)
  if (!item) throw new Error(`unknown menu ${id}`)
  return item
}
