'use client'

import { NotAvailable, PageHeader } from '@/components/ui'

export default function SendersPage() {
  return (
    <>
      <PageHeader title="Senders" lead="Sender addresses and identities." />
      <NotAvailable title="Senders">
        The API has no sender or identity resource yet. A message may be sent from any address on a
        verified domain, which you manage under Domains.
      </NotAvailable>
    </>
  )
}
