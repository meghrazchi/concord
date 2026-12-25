'use client'

import { useState } from 'react'
import { Button, Card, DataTable, ErrorNote, Field, SelectField, useAction } from '@/components/ui'
import { ApiError, api, get, getActiveOrg, setActiveOrg, userError } from '@/lib/api'
import type { MailHit } from '@/lib/content-types'
import { formatDateTime } from '@/lib/format'
import type { Membership, SessionResponse } from '@/lib/types'

interface Found {
  hits: MailHit[]
  next: string | null
  total: number
  query: string
}

// The search API takes the console session, not the mailbox's app password, so
// it needs the organization of the member who is signed in to the console.
async function memberships(): Promise<Membership[]> {
  try {
    return (await api<SessionResponse>('GET', '/console/v1/session')).memberships
  } catch (error) {
    if (error instanceof ApiError && error.status === 401)
      throw userError('Sign in to the console first: search uses your console session.')
    throw error
  }
}

export function MailSearch() {
  const [query, setQuery] = useState('')
  const [orgs, setOrgs] = useState<Membership[]>([])
  const [orgId, setOrgId] = useState('')
  const [found, setFound] = useState<Found>()
  const action = useAction()
  const search = (text: string, cursor?: string) =>
    action.run(async () => {
      const mine = orgs.length > 0 ? orgs : await memberships()
      setOrgs(mine)
      const wanted = orgId || getActiveOrg()
      setActiveOrg(mine.find((m) => m.org_id === wanted)?.org_id ?? mine[0]?.org_id ?? '')
      const page = await get<{
        data: MailHit[]
        next_cursor: string | null
        estimated_total: number
      }>('/v1/mail/search', { q: text, limit: 25, cursor })
      setFound((previous) => ({
        hits: cursor && previous ? [...previous.hits, ...page.data] : page.data,
        next: page.next_cursor,
        total: page.estimated_total,
        query: text,
      }))
    })
  return (
    <Card title="Search mail">
      <p className="mb-3 text-neutral-700">
        Searches the mailboxes your console account owns. Results list the messages; open them in
        their folder.
      </p>
      <form
        role="search"
        onSubmit={(event) => {
          event.preventDefault()
          void search(query)
        }}
      >
        <ErrorNote error={action.error} />
        {orgs.length > 1 ? (
          <SelectField
            label="Organization to search"
            value={orgId || getActiveOrg()}
            onChange={(e) => {
              setOrgId(e.target.value)
              setFound(undefined)
            }}
            options={orgs.map((m) => ({ value: m.org_id, label: m.org_id }))}
          />
        ) : null}
        <Field
          label="Search words"
          type="search"
          value={query}
          hint='For example: invoice from:ana@example.org has:attachment "exact phrase".'
          onChange={(e) => {
            setQuery(e.target.value)
          }}
        />
        <Button type="submit" disabled={action.busy}>
          Search
        </Button>
      </form>
      {found ? (
        <div className="mt-4">
          <p role="status" className="mb-2">
            About {found.total} results.
          </p>
          <DataTable
            caption="Search results"
            rows={found.hits}
            rowKey={(h) => `${h.mailbox_id}/${h.message_id}`}
            empty="No message matches."
            columns={[
              { header: 'From', cell: (h) => h.from_name ?? h.from_address ?? 'unknown' },
              { header: 'Subject', cell: (h) => h.subject || '(no subject)' },
              { header: 'Folder', cell: (h) => h.folder ?? 'unknown' },
              { header: 'Received', cell: (h) => formatDateTime(h.received_at) },
              { header: 'Attachment', cell: (h) => (h.has_attachment ? 'yes' : 'no') },
            ]}
          />
          {found.next ? (
            <Button
              className="mt-3"
              disabled={action.busy}
              onClick={() => void search(found.query, found.next ?? undefined)}
            >
              More results
            </Button>
          ) : null}
        </div>
      ) : null}
    </Card>
  )
}
