'use client'

import { type SyntheticEvent, useState } from 'react'
import { Button, Card, DataTable, ErrorNote, Field, PageHeader, SelectField } from '@/components/ui'
import { get } from '@/lib/api'
import { formatTime, orElse, utcTimeOf } from '@/lib/format'
import type { AuditEvent, AuditEventList } from '@/lib/types'
import { useResource } from '@/lib/use-resource'

const actorTypes = [
  { value: 'staff', label: 'Platform staff' },
  { value: '', label: 'Everyone' },
  { value: 'user', label: 'Console users' },
  { value: 'credential', label: 'API keys' },
  { value: 'mcp_token', label: 'MCP tokens' },
  { value: 'system', label: 'System' },
]

interface Filters {
  organization_id: string
  actor_type: string
  actor_id: string
  action: string
  from: string
  to: string
}

const initialFilters: Filters = {
  organization_id: '',
  actor_type: 'staff',
  actor_id: '',
  action: '',
  from: '',
  to: '',
}

/** The query of the applied filters; the date fields are read as UTC. */
function queryOf(filters: Filters) {
  return {
    ...filters,
    organization_id: filters.organization_id.trim(),
    actor_id: filters.actor_id.trim(),
    action: filters.action.trim(),
    from: utcTimeOf(filters.from),
    to: utcTimeOf(filters.to),
    page_size: 50,
  }
}

function FilterForm({ onApply }: { onApply: (filters: Filters) => void }) {
  const [draft, setDraft] = useState(initialFilters)
  const bind = (name: keyof Filters) => ({
    name,
    value: draft[name],
    onChange: (event: { target: { value: string } }) => {
      setDraft((current) => ({ ...current, [name]: event.target.value }))
    },
  })
  function submit(event: SyntheticEvent) {
    event.preventDefault()
    onApply(draft)
  }
  return (
    <form onSubmit={submit} className="grid gap-x-4 sm:grid-cols-2">
      <Field
        label="Organization ID"
        hint="Empty for every organization."
        {...bind('organization_id')}
      />
      <SelectField label="Done by" options={actorTypes} {...bind('actor_type')} />
      <Field label="Actor ID" {...bind('actor_id')} />
      <Field
        label="Action"
        hint="Exact, or a prefix ending in a dot: privacy."
        {...bind('action')}
      />
      <Field label="From (UTC)" type="datetime-local" {...bind('from')} />
      <Field label="Before (UTC)" type="datetime-local" {...bind('to')} />
      <div>
        <Button type="submit" tone="primary">
          Apply filters
        </Button>
      </div>
    </form>
  )
}

function Events({ filters }: { filters: Filters }) {
  const query = queryOf(filters)
  const first = useResource<AuditEventList>(`audit:${JSON.stringify(query)}`, (signal) =>
    get<AuditEventList>('/audit', query, signal),
  )
  const [more, setMore] = useState<{ rows: AuditEvent[]; next?: string }>()
  const [loadError, setLoadError] = useState<unknown>()
  const [busy, setBusy] = useState(false)
  const rows = [...(first.data?.events ?? []), ...(more?.rows ?? [])]
  const next = more ? more.next : first.data?.page?.next_page_token

  function loadMore(token: string) {
    setBusy(true)
    setLoadError(undefined)
    get<AuditEventList>('/audit', { ...query, page_token: token })
      .then((page) => {
        setMore({
          rows: [...(more?.rows ?? []), ...(page.events ?? [])],
          next: page.page?.next_page_token,
        })
      })
      .catch((failure: unknown) => {
        setLoadError(failure)
      })
      .finally(() => {
        setBusy(false)
      })
  }

  return (
    <Card title="Events">
      <ErrorNote error={first.error ?? loadError} />
      {first.data ? (
        <DataTable
          caption="Audit events, newest first"
          empty="No event matches these filters."
          rows={rows}
          rowKey={(row) => row.id}
          columns={[
            { header: 'Time', cell: (row) => formatTime(row.occur_time) },
            { header: 'Organization', cell: (row) => orElse(row.organization_id, 'none') },
            {
              header: 'Done by',
              cell: (row) => `${orElse(row.actor_type, 'unknown')} ${row.actor_id ?? ''}`,
            },
            { header: 'Action', cell: (row) => orElse(row.action, 'unknown') },
            { header: 'Result', cell: (row) => orElse(row.result_reason, 'none') },
            { header: 'Request', cell: (row) => orElse(row.request_id, 'none') },
          ]}
        />
      ) : first.error ? null : (
        <p role="status">Loading…</p>
      )}
      {next ? (
        <div className="mt-3">
          <Button
            disabled={busy}
            onClick={() => {
              loadMore(next)
            }}
          >
            Load more
          </Button>
        </div>
      ) : null}
    </Card>
  )
}

export default function AuditPage() {
  const [applied, setApplied] = useState({ filters: initialFilters, revision: 0 })
  return (
    <>
      <PageHeader
        title="Audit"
        lead="The audit log of every organization, starting with what platform staff did. It holds opaque IDs and action names, never content."
      />
      <Card title="Filters">
        <FilterForm
          onApply={(filters) => {
            setApplied((current) => ({ filters, revision: current.revision + 1 }))
          }}
        />
      </Card>
      {/* A new key per search drops the pages loaded for the one before. */}
      <Events key={applied.revision} filters={applied.filters} />
    </>
  )
}
