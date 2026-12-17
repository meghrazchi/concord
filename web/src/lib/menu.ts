import type { Role } from './types'

// The organization console's menus and who sees them: the table of the
// ADR-007 addendum "the organization console's menus". Hiding a menu is a
// convenience; the Mail Core enforces the scopes on every call.

export type Access = 'write' | 'read' | 'none'

export interface MenuItem {
  id: string
  label: string
  href: string
  access: Record<Role, Access>
}

const all = (access: Access): Record<Role, Access> => ({
  owner: access,
  admin: access,
  developer: access,
  marketer: access,
  mailbox_user: access,
})

function row(roles: Partial<Record<Role, Access>>): Record<Role, Access> {
  return { ...all('none'), owner: 'write', admin: 'write', ...roles }
}

export const menu: readonly MenuItem[] = [
  {
    id: 'overview',
    label: 'Overview',
    href: '/',
    access: row({ developer: 'write', marketer: 'write' }),
  },
  { id: 'domains', label: 'Domains', href: '/domains/', access: row({ developer: 'write' }) },
  { id: 'senders', label: 'Senders', href: '/senders/', access: row({ developer: 'write' }) },
  { id: 'mailboxes', label: 'Users and mailboxes', href: '/mailboxes/', access: row({}) },
  { id: 'team', label: 'Team and roles', href: '/team/', access: row({}) },
  { id: 'keys', label: 'API keys and SMTP', href: '/keys/', access: row({ developer: 'write' }) },
  { id: 'webhooks', label: 'Webhooks', href: '/webhooks/', access: row({ developer: 'write' }) },
  {
    id: 'templates',
    label: 'Templates',
    href: '/templates/',
    access: row({ developer: 'write', marketer: 'write' }),
  },
  {
    id: 'contacts',
    label: 'Contacts and audiences',
    href: '/contacts/',
    access: row({ marketer: 'write' }),
  },
  { id: 'campaigns', label: 'Campaigns', href: '/campaigns/', access: row({ marketer: 'write' }) },
  {
    id: 'deliverability',
    label: 'Deliverability',
    href: '/deliverability/',
    access: row({ developer: 'read', marketer: 'read' }),
  },
  { id: 'security', label: 'Security', href: '/security/', access: row({ mailbox_user: 'write' }) },
  { id: 'compliance', label: 'Compliance and privacy', href: '/compliance/', access: row({}) },
  { id: 'billing', label: 'Billing and usage', href: '/billing/', access: row({}) },
  {
    id: 'integrations',
    label: 'Integrations',
    href: '/integrations/',
    access: row({ developer: 'write' }),
  },
  {
    id: 'webmail',
    label: 'Own mailbox',
    href: '/webmail/',
    access: { ...all('none'), mailbox_user: 'write' },
  },
]

export function accessFor(menuId: string, role: Role): Access {
  return menu.find((item) => item.id === menuId)?.access[role] ?? 'none'
}

export function menuFor(role: Role): MenuItem[] {
  return menu.filter((item) => item.access[role] !== 'none')
}
