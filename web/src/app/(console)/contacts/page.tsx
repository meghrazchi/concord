'use client'

import { Suspense, lazy, useState } from 'react'
import { ContactActions } from '@/components/contacts/contact-actions'
import {
  Badge,
  Card,
  ErrorNote,
  ListView,
  PageHeader,
  SelectField,
  useAction,
} from '@/components/ui'
import { formatDateTime } from '@/lib/format'
import { useAccess } from '@/lib/session'
import type { Contact } from '@/lib/types'
import { usePagedList } from '@/lib/use-resource'

const Audiences = lazy(async () => ({
  default: (await import('@/components/contacts/audiences')).Audiences,
}))
const ContactForm = lazy(async () => ({
  default: (await import('@/components/contacts/contact-form')).ContactForm,
}))
const ContactImport = lazy(async () => ({
  default: (await import('@/components/contacts/contact-import')).ContactImport,
}))
const ConfirmationForm = lazy(async () => ({
  default: (await import('@/components/contacts/confirmation-form')).ConfirmationForm,
}))

const statuses = ['', 'pending', 'subscribed', 'unsubscribed', 'bounced', 'complained'].map(
  (s) => ({ value: s, label: s || 'All statuses' }),
)

export default function ContactsPage() {
  const canWrite = useAccess('contacts') === 'write'
  const [status, setStatus] = useState('')
  const list = usePagedList<Contact>('/v1/contacts', { status })
  const [confirming, setConfirming] = useState<Contact>()
  const action = useAction()
  return (
    <>
      <PageHeader
        title="Contacts and audiences"
        lead="The contact book with consent status, and the audiences campaigns send to."
      />
      <Card title="Contacts">
        <ErrorNote error={action.error} />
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
            {
              header: 'Actions',
              cell: (c) => (
                <ContactActions
                  contact={c}
                  canWrite={canWrite}
                  busy={action.busy}
                  run={action.run}
                  onErased={list.reload}
                  onConfirm={() => {
                    setConfirming(c)
                  }}
                />
              ),
            },
          ]}
        />
      </Card>
      <Suspense fallback={<p role="status">Loading…</p>}>
        {confirming ? (
          <ConfirmationForm
            key={confirming.id}
            contact={confirming}
            onClose={() => {
              setConfirming(undefined)
            }}
          />
        ) : null}
        {canWrite ? (
          <>
            <ContactForm onSaved={list.reload} />
            <ContactImport onImported={list.reload} />
          </>
        ) : null}
        <Audiences canWrite={canWrite} />
      </Suspense>
    </>
  )
}
