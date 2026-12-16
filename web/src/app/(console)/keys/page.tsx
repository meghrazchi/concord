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
  SelectField,
  useAction,
} from '@/components/ui'
import { del, post } from '@/lib/api'
import { formatDateTime } from '@/lib/format'
import { useAccess } from '@/lib/session'
import type { Credential } from '@/lib/types'
import { usePagedList } from '@/lib/use-resource'

const kinds = ['live', 'test', 'smtp', 'mcp'].map((k) => ({ value: k, label: k }))
const defaultScopes: Record<string, string> = {
  live: 'send:tx',
  test: 'send:tx',
  smtp: 'send:tx',
  mcp: 'send:tx, campaign:draft',
}

export default function KeysPage() {
  const canWrite = useAccess('keys') === 'write'
  const list = usePagedList<Credential>('/v1/credentials')
  const [name, setName] = useState('')
  const [kind, setKind] = useState('live')
  const [scopes, setScopes] = useState(defaultScopes.live ?? '')
  const [secret, setSecret] = useState<string>()
  const action = useAction()
  return (
    <>
      <PageHeader
        title="API keys and SMTP"
        lead="Keys for the REST API, SMTP submission and agents. The secret is shown once, at creation."
      />
      {secret ? (
        <SecretOnce
          label="Secret"
          secret={secret}
          onDone={() => {
            setSecret(undefined)
          }}
        />
      ) : null}
      {canWrite ? (
        <Card title="Create a key">
          <form
            onSubmit={(event) => {
              event.preventDefault()
              void action
                .run(async () => {
                  const created = await post<{ secret: string }>('/v1/credentials', {
                    name,
                    kind,
                    scopes: scopes
                      .split(',')
                      .map((s) => s.trim())
                      .filter(Boolean),
                  })
                  setSecret(created.secret)
                  setName('')
                })
                .then((ok) => {
                  if (ok) list.reload()
                })
            }}
          >
            <ErrorNote error={action.error} />
            <Field
              label="Name"
              value={name}
              onChange={(e) => {
                setName(e.target.value)
              }}
              required
            />
            <SelectField
              label="Kind"
              value={kind}
              onChange={(e) => {
                setKind(e.target.value)
                setScopes(defaultScopes[e.target.value] ?? '')
              }}
              options={kinds}
            />
            <Field
              label="Scopes"
              value={scopes}
              onChange={(e) => {
                setScopes(e.target.value)
              }}
              hint="Comma separated, for example send:tx, template:read."
              required
            />
            <Button type="submit" tone="primary" disabled={action.busy}>
              Create key
            </Button>
          </form>
        </Card>
      ) : null}
      <Card title="Keys">
        <ListView
          list={list}
          caption="API keys"
          rowKey={(c) => c.id}
          empty="No keys yet."
          columns={[
            { header: 'Name', cell: (c) => c.name },
            { header: 'Kind', cell: (c) => c.kind },
            { header: 'Prefix', cell: (c) => <code>{c.key_prefix}</code> },
            { header: 'Scopes', cell: (c) => c.scopes.join(', ') },
            { header: 'Last used', cell: (c) => formatDateTime(c.last_used_at) },
            {
              header: 'Status',
              cell: (c) =>
                c.revoked_at ? (
                  <Badge>revoked</Badge>
                ) : canWrite ? (
                  <Button
                    tone="danger"
                    disabled={action.busy}
                    onClick={() => {
                      if (window.confirm(`Revoke ${c.name}?`))
                        void action
                          .run(async () => {
                            await del(`/v1/credentials/${c.id}`)
                          })
                          .then((ok) => {
                            if (ok) list.reload()
                          })
                    }}
                  >
                    Revoke<span className="sr-only"> {c.name}</span>
                  </Button>
                ) : (
                  <Badge>active</Badge>
                ),
            },
          ]}
        />
      </Card>
      <Card title="Mailbox app passwords">
        <p>
          App passwords for IMAP, SMTP clients and webmail belong to a mailbox: create them under
          Users and mailboxes.
        </p>
      </Card>
    </>
  )
}
