'use client'

import { useState } from 'react'
import { Badge, Card, ListView, PageHeader, SelectField } from '@/components/ui'
import { formatDateTime } from '@/lib/format'
import type { Contact } from '@/lib/types'
import { usePagedList } from '@/lib/use-resource'

const statuses = ['', 'pending', 'subscribed', 'unsubscribed', 'bounced', 'complained'].map(
  (s) => ({ value: s, label: s || 'All statuses' }),
)

export default function ContactsPage() {
  const [status, setStatus] = useState('')
  const list = usePagedList<Contact>('/v1/contacts', { status })
  return (
    <>
      <PageHeader
        title="Contacts and audiences"
        lead="The contact book with consent status. Audiences, segments and CSV imports are available through the API and SDK; their console pages are not built yet."
      />
      <Card title="Contacts">
        <SelectField
          label="Status"
          value={status}
          onChange={(e) => {
            setStatus(e.target.value)
          }}
          options={statuses}
        />
        <ListView
          list={list}
          caption="Contacts"
          rowKey={(c) => c.id}
          empty="No contacts."
          columns={[
            { header: 'Email', cell: (c) => c.email },
            { header: 'Status', cell: (c) => <Badge>{c.status}</Badge> },
            { header: 'Time zone', cell: (c) => c.timezone ?? 'not set' },
            { header: 'Added', cell: (c) => formatDateTime(c.created_at) },
          ]}
        />
      </Card>
    </>
  )
}
