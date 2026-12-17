'use client'

import { useState } from 'react'
import {
  Badge,
  Button,
  Card,
  DataTable,
  ErrorNote,
  Field,
  ListView,
  Loading,
  Notice,
  PageHeader,
  useAction,
} from '@/components/ui'
import { ApiError, del, get, patch, post } from '@/lib/api'
import { formatDateTime } from '@/lib/format'
import { useAccess } from '@/lib/session'
import type { DnsPlan, Domain } from '@/lib/types'
import { useResource, usePagedList } from '@/lib/use-resource'

function Records({ domain }: { domain: Domain }) {
  const plan = useResource<DnsPlan>(`dns-plan:${domain.id}`, (signal) =>
    get<DnsPlan>(`/v1/domains/${domain.id}/dns-plan`, undefined, signal),
  )
  return (
    <Card title={`DNS records for ${domain.name}`}>
      <p className="mb-3 text-neutral-700">
        Publish these records at your DNS provider, then choose Verify. Required records must exist
        before the domain becomes active.
      </p>
      <Loading resource={plan}>
        {(data) => (
          <>
            <DataTable
              caption={`DNS records for ${domain.name}`}
              rows={data.records}
              rowKey={(r) => `${r.type}:${r.name}:${r.value}`}
              columns={[
                { header: 'Purpose', cell: (r) => r.purpose },
                { header: 'Type', cell: (r) => r.type },
                { header: 'Name', cell: (r) => <code className="break-all">{r.name}</code> },
                {
                  header: 'Value',
                  cell: (r) => (
                    <code className="break-all">
                      {r.priority ? `${String(r.priority)} ` : ''}
                      {r.value}
                    </code>
                  ),
                },
                { header: 'Required', cell: (r) => (r.required ? 'yes' : 'optional') },
              ]}
            />
            {data.bimi_notice ? (
              <p className="mt-3 text-sm text-neutral-700">{data.bimi_notice}</p>
            ) : null}
          </>
        )}
      </Loading>
    </Card>
  )
}

function DisputeForm({ initialName }: { initialName: string }) {
  const [name, setName] = useState(initialName)
  const [contact, setContact] = useState('')
  const [record, setRecord] = useState<string>()
  const action = useAction()
  return (
    <Card title="Dispute a domain claim">
      <p className="mb-3 text-neutral-700">
        Another organization has verified this name. If it is yours, open a dispute: publish the
        record we show you as evidence and Concord staff decide.
      </p>
      <form
        onSubmit={(event) => {
          event.preventDefault()
          void action.run(async () => {
            const dispute = await post<{ record?: { name: string; value: string; type: string } }>(
              '/v1/domain-disputes',
              { name, contact },
            )
            setRecord(
              dispute.record
                ? `${dispute.record.type} ${dispute.record.name} ${dispute.record.value}`
                : 'Dispute opened.',
            )
          })
        }}
      >
        <ErrorNote error={action.error} />
        <Field
          label="Domain name"
          value={name}
          onChange={(e) => {
            setName(e.target.value)
          }}
          required
        />
        <Field
          label="How staff can reach you"
          value={contact}
          onChange={(e) => {
            setContact(e.target.value)
          }}
          required
        />
        <Button type="submit" disabled={action.busy}>
          Open dispute
        </Button>
      </form>
      {record ? (
        <Notice tone="success" title="Dispute opened. Publish this record as evidence:">
          <code className="break-all">{record}</code>
        </Notice>
      ) : null}
    </Card>
  )
}

export default function DomainsPage() {
  const canWrite = useAccess('domains') === 'write'
  const list = usePagedList<Domain>('/v1/domains')
  const [name, setName] = useState('')
  const [selected, setSelected] = useState<Domain>()
  const [dispute, setDispute] = useState<string>()
  const action = useAction()
  const rowAction = useAction()

  return (
    <>
      <PageHeader
        title="Domains"
        lead="Add a sending domain, publish its DNS records and verify them."
      />
      {canWrite ? (
        <Card title="Add a domain">
          <form
            onSubmit={(event) => {
              event.preventDefault()
              setDispute(undefined)
              void action
                .run(async () => {
                  const created = await post<Domain>('/v1/domains', { name })
                  setSelected(created)
                  setName('')
                })
                .then((ok) => {
                  if (ok) list.reload()
                })
            }}
          >
            {action.error instanceof ApiError &&
            action.error.reason === 'DOMAIN_ALREADY_VERIFIED' ? (
              <Notice tone="error" title="This name is already verified by another organization">
                <Button
                  onClick={() => {
                    setDispute(name)
                  }}
                >
                  Open a dispute
                </Button>
              </Notice>
            ) : (
              <ErrorNote error={action.error} />
            )}
            <Field
              label="Domain name"
              value={name}
              onChange={(e) => {
                setName(e.target.value)
              }}
              placeholder="example.com"
              required
            />
            <Button type="submit" tone="primary" disabled={action.busy}>
              Add domain
            </Button>
          </form>
        </Card>
      ) : null}
      {dispute !== undefined ? <DisputeForm initialName={dispute} /> : null}
      {selected ? <Records domain={selected} /> : null}
      <Card title="Your domains">
        <ErrorNote error={rowAction.error} />
        <ListView
          list={list}
          caption="Domains"
          rowKey={(d) => d.id}
          empty="No domains yet. Add one above."
          columns={[
            { header: 'Domain', cell: (d) => d.name },
            { header: 'Status', cell: (d) => <Badge>{d.status}</Badge> },
            { header: 'Verified', cell: (d) => formatDateTime(d.verified_at) },
            {
              header: 'Actions',
              cell: (d) => (
                <div className="flex flex-wrap gap-2">
                  <Button
                    onClick={() => {
                      setSelected(d)
                    }}
                  >
                    DNS records<span className="sr-only"> for {d.name}</span>
                  </Button>
                  {canWrite ? (
                    <>
                      <Button
                        disabled={rowAction.busy}
                        onClick={() =>
                          void rowAction
                            .run(async () => {
                              await post(`/v1/domains/${d.id}/verify`)
                            })
                            .then((ok) => {
                              if (ok) list.reload()
                            })
                        }
                      >
                        Verify<span className="sr-only"> {d.name}</span>
                      </Button>
                      <Button
                        disabled={rowAction.busy}
                        onClick={() =>
                          void rowAction
                            .run(async () => {
                              await patch(`/v1/domains/${d.id}`, { paused: d.status !== 'paused' })
                            })
                            .then((ok) => {
                              if (ok) list.reload()
                            })
                        }
                      >
                        {d.status === 'paused' ? 'Resume' : 'Pause'}
                        <span className="sr-only"> {d.name}</span>
                      </Button>
                      <Button
                        tone="danger"
                        disabled={rowAction.busy}
                        onClick={() => {
                          if (window.confirm(`Delete ${d.name}? Keys bound to it are revoked.`)) {
                            void rowAction
                              .run(async () => {
                                await del(`/v1/domains/${d.id}`)
                              })
                              .then((ok) => {
                                if (ok) {
                                  setSelected(undefined)
                                  list.reload()
                                }
                              })
                          }
                        }}
                      >
                        Delete<span className="sr-only"> {d.name}</span>
                      </Button>
                    </>
                  ) : null}
                </div>
              ),
            },
          ]}
        />
      </Card>
      {canWrite ? (
        <Card title="Domain ownership">
          <Button
            onClick={() => {
              setDispute('')
            }}
          >
            Dispute a domain claim
          </Button>
        </Card>
      ) : null}
    </>
  )
}
