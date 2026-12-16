import { describe, expect, it } from 'vitest'
import { accessFor, menu, menuFor } from '@/lib/menu'
import type { Role } from '@/lib/types'

// The role-by-menu table of the ADR-007 addendum, written out once more here
// so a change to the menus has to change a test as well.
const adrTable: Record<string, Partial<Record<Role, 'write' | 'read'>>> = {
  overview: { owner: 'write', admin: 'write', developer: 'write', marketer: 'write' },
  domains: { owner: 'write', admin: 'write', developer: 'write' },
  senders: { owner: 'write', admin: 'write', developer: 'write' },
  mailboxes: { owner: 'write', admin: 'write' },
  team: { owner: 'write', admin: 'write' },
  keys: { owner: 'write', admin: 'write', developer: 'write' },
  webhooks: { owner: 'write', admin: 'write', developer: 'write' },
  templates: { owner: 'write', admin: 'write', developer: 'write', marketer: 'write' },
  contacts: { owner: 'write', admin: 'write', marketer: 'write' },
  campaigns: { owner: 'write', admin: 'write', marketer: 'write' },
  deliverability: { owner: 'write', admin: 'write', developer: 'read', marketer: 'read' },
  security: { owner: 'write', admin: 'write', mailbox_user: 'write' },
  compliance: { owner: 'write', admin: 'write' },
  billing: { owner: 'write', admin: 'write' },
  integrations: { owner: 'write', admin: 'write', developer: 'write' },
  webmail: { mailbox_user: 'write' },
}
const roles: Role[] = ['owner', 'admin', 'developer', 'marketer', 'mailbox_user']

describe('menus by role', () => {
  it('has exactly the menus of the ADR, in order, with unique ids and links', () => {
    expect(menu.map((item) => item.id)).toEqual(Object.keys(adrTable))
    expect(new Set(menu.map((item) => item.href)).size).toBe(menu.length)
  })

  for (const [menuId, expected] of Object.entries(adrTable)) {
    for (const role of roles) {
      it(`${menuId} is ${expected[role] ?? 'hidden'} for ${role}`, () => {
        expect(accessFor(menuId, role)).toBe(expected[role] ?? 'none')
      })
    }
  }

  it('shows the owner every console menu and a mailbox user only two', () => {
    expect(menuFor('owner')).toHaveLength(15)
    expect(menuFor('mailbox_user').map((item) => item.id)).toEqual(['security', 'webmail'])
  })

  it('treats an unknown menu as hidden', () => {
    expect(accessFor('staff', 'owner')).toBe('none')
  })
})
