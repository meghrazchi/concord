'use client'

import { useState } from 'react'
import {
  Badge,
  Button,
  Card,
  ErrorNote,
  Field,
  ListView,
  PageHeader,
  SecretOnce,
  useAction,
} from '@/components/ui'
import { del, post } from '@/lib/api'
import { formatDateTime } from '@/lib/format'
import { useAccess } from '@/lib/session'
import type { WebhookDelivery, WebhookEndpoint } from '@/lib/types'
import { usePagedList } from '@/lib/use-resource'

function Deliveries({ endpoint, canWrite }: { endpoint: WebhookEndpoint; canWrite: boolean }) {
  const list = usePagedList<WebhookDelivery>(`/v1/webhooks/${endpoint.id}/deliveries`, {}, 25)
  const action = useAction()
  return (
    <Card title={`Deliveries to ${endpoint.url}`}>
      <ErrorNote error={action.error} />
      <ListView
        list={list}
        caption={`Deliveries to ${endpoint.url}`}
        rowKey={(d) => d.id}
        empty="No deliveries yet."
        columns={[
          { header: 'Event', cell: (d) => d.event_type ?? d.id },
          { header: 'Status', cell: (d) => <Badge>{d.status}</Badge> },
          { header: 'Attempts', cell: (d) => String(d.attempts) },
          {
            header: 'Last code',
            cell: (d) => (d.last_http_code ? String(d.last_http_code) : 'none'),
          },
          {
            header: 'Actions',
            cell: (d) =>
              canWrite ? (
                <Button
                  disabled={action.busy}
                  onClick={() =>
                    void action
                      .run(async () => {
                        await post(`/v1/webhooks/deliveries/${d.id}/replay`)
                      })
                      .then((ok) => {
                        if (ok) list.reload()
                      })
                  }
                >
                  Replay<span className="sr-only"> delivery {d.id}</span>
                </Button>
              ) : null,
          },
        ]}
      />
    </Card>
  )
}

export default function WebhooksPage() {
  const canWrite = useAccess('webhooks') === 'write'
  const list = usePagedList<WebhookEndpoint>('/v1/webhooks')
  const [url, setUrl] = useState('')
  const [events, setEvents] = useState('email.delivered, email.bounced')
  const [secret, setSecret] = useState<string>()
  const [selected, setSelected] = useState<WebhookEndpoint>()
  const action = useAction()
  return (
    <>
      <PageHeader
        title="Webhooks"
        lead="Endpoints that receive signed delivery and domain events."
      />
      {secret ? (
        <SecretOnce
          label="Signing secret"
          secret={secret}
          onDone={() => {
            setSecret(undefined)
          }}
        />
      ) : null}
      {canWrite ? (
        <Card title="Add an endpoint">
          <form
            onSubmit={(event) => {
              event.preventDefault()
              void action
                .run(async () => {
                  const created = await post<{ signing_secret: string }>('/v1/webhooks', {
                    url,
                    events: events
                      .split(',')
                      .map((e) => e.trim())
                      .filter(Boolean),
                  })
                  setSecret(created.signing_secret)
                  setUrl('')
                })
                .then((ok) => {
                  if (ok) list.reload()
                })
            }}
          >
            <ErrorNote error={action.error} />
            <Field
              label="HTTPS URL"
              type="url"
              value={url}
              onChange={(e) => {
                setUrl(e.target.value)
              }}
              required
            />
            <Field
              label="Events"
              value={events}
              onChange={(e) => {
                setEvents(e.target.value)
              }}
              hint="Comma separated, for example email.delivered, domain.verified."
              required
            />
            <Button type="submit" tone="primary" disabled={action.busy}>
              Add endpoint
            </Button>
          </form>
        </Card>
      ) : null}
      <Card title="Endpoints">
        <ListView
          list={list}
          caption="Webhook endpoints"
          rowKey={(w) => w.id}
          empty="No endpoints yet."
          columns={[
            { header: 'URL', cell: (w) => <span className="break-all">{w.url}</span> },
            { header: 'Events', cell: (w) => w.events.join(', ') },
            {
              header: 'Status',
              cell: (w) => <Badge>{w.active ? 'active' : (w.disabled_reason ?? 'disabled')}</Badge>,
            },
            {
              header: 'Failing since',
              cell: (w) => (w.failing_since ? formatDateTime(w.failing_since) : 'no'),
            },
            {
              header: 'Actions',
              cell: (w) => (
                <div className="flex gap-2">
                  <Button
                    onClick={() => {
                      setSelected(w)
                    }}
                  >
                    Deliveries<span className="sr-only"> of {w.url}</span>
                  </Button>
                  {canWrite ? (
                    <Button
                      tone="danger"
                      onClick={() => {
                        if (window.confirm('Delete this endpoint?'))
                          void del(`/v1/webhooks/${w.id}`).then(() => {
                            setSelected(undefined)
                            list.reload()
                          })
                      }}
                    >
                      Delete<span className="sr-only"> {w.url}</span>
                    </Button>
                  ) : null}
                </div>
              ),
            },
          ]}
        />
      </Card>
      {selected ? <Deliveries key={selected.id} endpoint={selected} canWrite={canWrite} /> : null}
    </>
  )
}
