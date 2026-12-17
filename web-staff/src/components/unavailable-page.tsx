'use client'

import { menuById } from '@/lib/menu'
import { NotAvailable, PageHeader } from './ui'

/**
 * A menu the Mail Core has no RPC for yet (the session reports it as
 * `backing: none`). It says so; it never shows made-up data.
 */
export function UnavailablePage({ menuId }: { menuId: string }) {
  const item = menuById(menuId)
  return (
    <>
      <PageHeader title={item.label} lead={item.purpose} />
      <NotAvailable title={item.label}>
        The Mail Core has no operation behind this menu yet, so there is nothing to show or change
        here. It will appear when the core serves it.
      </NotAvailable>
    </>
  )
}
