'use client'

import { useState } from 'react'
import { Button, Field, ListView, SelectField } from '@/components/ui'
import { formatDateTime } from '@/lib/format'
import type { AuditEvent } from '@/lib/types'
import { usePagedList } from '@/lib/use-resource'

const actorTypes = [
  { value: '', label: 'Anyone' },
  { value: 'user', label: 'Members' },
  { value: 'credential', label: 'API keys' },
  { value: 'mcp_token', label: 'Agents (OAuth)' },
  { value: 'staff', label: 'Concord staff' },
  { value: 'system', label: 'System' },
]

interface Filters {
  actor_type: string
  action: string
  from: string
  to: string
}

const noFilters: Filters = { actor_type: '', action: '', from: '', to: '' }

/** The start of a day picked in a date field, as the API wants it (UTC). */
function startOfDay(date: string, addDays = 0): string {
  if (!date) return ''
  const day = new Date(`${date}T00:00:00Z`)
  day.setUTCDate(day.getUTCDate() + addDays)
  return day.toISOString()
}

/** The organization's audit log with its filters. */
export function AuditLog() {
  const [draft, setDraft] = useState(noFilters)
  const [applied, setApplied] = useState(noFilters)
  const list = usePagedList<AuditEvent>('/v1/audit', {
    actor_type: applied.actor_type,
    action: applied.action.trim(),
    from: startOfDay(applied.from),
    // "To" includes the whole day; the API's bound is exclusive.
    to: startOfDay(applied.to, 1),
  })
  const set = (name: keyof Filters) => (event: { target: { value: string } }) => {
    setDraft({ ...draft, [name]: event.target.value })
  }
  return (
    <>
      <form
        onSubmit={(event) => {
          event.preventDefault()
          setApplied(draft)
        }}
      >
        <SelectField
          label="Who"
          value={draft.actor_type}
          onChange={set('actor_type')}
          options={actorTypes}
        />
        <Field
          label="Action"
          value={draft.action}
          onChange={set('action')}
          hint="An exact name, or a prefix ending in a dot, for example domain."
        />
        <Field label="From (UTC)" type="date" value={draft.from} onChange={set('from')} />
        <Field label="To (UTC)" type="date" value={draft.to} onChange={set('to')} />
        <div className="mb-3">
          <Button type="submit">Filter</Button>
        </div>
      </form>
      <ListView
        list={list}
        caption="Audit events"
        rowKey={(event) => event.id}
        empty="No matching events."
        columns={[
          { header: 'When', cell: (event) => formatDateTime(event.occurred_at) },
          {
            header: 'Who',
            cell: (event) => (
              <>
                {event.actor_type} <code>{event.actor_id}</code>
              </>
            ),
          },
          {
            header: 'Action',
            cell: (event) =>
              event.tool_name ? `${event.action} (${event.tool_name})` : event.action,
          },
          { header: 'Result', cell: (event) => event.result_reason },
        ]}
      />
    </>
  )
}
