'use client'

import { useState } from 'react'
import { SettingsPanel } from '@/components/settings-panel'
import {
  Badge,
  Button,
  Card,
  ErrorNote,
  Field,
  ListView,
  Loading,
  NotAvailable,
  PageHeader,
  useAction,
} from '@/components/ui'
import { del, get, post } from '@/lib/api'
import { formatDateTime } from '@/lib/format'
import { useAccess } from '@/lib/session'
import type { Reputation, Suppression } from '@/lib/types'
import { useResource, usePagedList } from '@/lib/use-resource'

export default function DeliverabilityPage() {
  const canWrite = useAccess('deliverability') === 'write'
  const reputation = useResource<Reputation>('reputation', (signal) =>
    get<Reputation>('/v1/reputation', undefined, signal),
  )
  const list = usePagedList<Suppression>('/v1/suppressions')
  const [email, setEmail] = useState('')
  const action = useAction()
  return (
    <>
      <PageHeader
        title="Deliverability"
        lead="Sending reputation, the suppression list and sending limits."
      />
      <Card title="Sending status">
        <Loading resource={reputation}>
          {(data) => (
            <>
              <p className="mb-2">
                Volume this hour: {data.hour_volume} of {data.volume_limit}.
              </p>
              {data.breakers.length === 0 ? (
                <p>No sending limits are active.</p>
              ) : (
                <ul className="list-disc pl-5">
                  {data.breakers.map((b) => (
                    <li key={`${b.scope}:${b.stream}:${b.domain_name ?? ''}`}>
                      {b.stream} ({b.scope}
                      {b.domain_name ? `, ${b.domain_name}` : ''}): <Badge>{b.state}</Badge>
                      {b.cause ? ` because of ${b.cause}` : ''}
                      {b.review_required ? ' · held for review by support' : ''}
                    </li>
                  ))}
                </ul>
              )}
            </>
          )}
        </Loading>
      </Card>
      <Card title="Suppression list">
        {canWrite ? (
          <form
            className="mb-4"
            onSubmit={(event) => {
              event.preventDefault()
              void action
                .run(async () => {
                  await post('/v1/suppressions', { email, reason: 'manual' })
                  setEmail('')
                })
                .then((ok) => {
                  if (ok) list.reload()
                })
            }}
          >
            <Field
              label="Suppress an address"
              type="email"
              value={email}
              onChange={(e) => {
                setEmail(e.target.value)
              }}
              required
            />
            <Button type="submit" disabled={action.busy}>
              Add to the list
            </Button>
          </form>
        ) : null}
        <ErrorNote error={action.error} />
        <ListView
          list={list}
          caption="Suppressed addresses"
          rowKey={(s) => s.id}
          empty="No suppressed addresses."
          columns={[
            { header: 'Address', cell: (s) => s.email },
            { header: 'Stream', cell: (s) => s.stream },
            { header: 'Reason', cell: (s) => s.reason },
            { header: 'Since', cell: (s) => formatDateTime(s.created_at) },
            {
              header: 'Actions',
              cell: (s) =>
                canWrite ? (
                  <Button
                    disabled={action.busy}
                    onClick={() =>
                      void action
                        .run(async () => {
                          await del(`/v1/suppressions/${encodeURIComponent(s.email)}`)
                        })
                        .then((ok) => {
                          if (ok) list.reload()
                        })
                    }
                  >
                    Remove<span className="sr-only"> {s.email}</span>
                  </Button>
                ) : null,
            },
          ]}
        />
      </Card>
      <SettingsPanel categoryPrefix="sending." title="Sending settings" canWrite={canWrite} />
      <NotAvailable title="DMARC and TLS reports">
        The DMARC aggregate and TLS reports are served per domain by the API; a console view is not
        built yet.
      </NotAvailable>
    </>
  )
}
