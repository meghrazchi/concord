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
  PageHeader,
  SecretOnce,
  SelectField,
  useAction,
} from '@/components/ui'
import { type Page, del, get, post } from '@/lib/api'
import { formatBytes } from '@/lib/format'
import { useAccess } from '@/lib/session'
import type { Domain, Mailbox } from '@/lib/types'
import { useResource, usePagedList } from '@/lib/use-resource'

function MailboxList({ domain, canWrite }: { domain: Domain; canWrite: boolean }) {
  const base = `/v1/domains/${domain.id}/mailboxes`
  const list = usePagedList<Mailbox>(base)
  const [localPart, setLocalPart] = useState('')
  const [secret, setSecret] = useState<string>()
  const action = useAction()
  return (
    <>
      {canWrite ? (
        <Card title={`New mailbox on ${domain.name}`}>
          <form
            onSubmit={(event) => {
              event.preventDefault()
              void action
                .run(async () => {
                  await post(base, { local_part: localPart })
                  setLocalPart('')
                })
                .then((ok) => {
                  if (ok) list.reload()
                })
            }}
          >
            <ErrorNote error={action.error} />
            <Field
              label="Local part"
              value={localPart}
              onChange={(e) => {
                setLocalPart(e.target.value)
              }}
              hint={`The part before @${domain.name}.`}
              required
            />
            <Button type="submit" tone="primary" disabled={action.busy}>
              Create mailbox
            </Button>
          </form>
        </Card>
      ) : null}
      {secret ? (
        <SecretOnce
          label="App password"
          secret={secret}
          onDone={() => {
            setSecret(undefined)
          }}
        />
      ) : null}
      <Card title={`Mailboxes on ${domain.name}`}>
        <ListView
          list={list}
          caption={`Mailboxes on ${domain.name}`}
          rowKey={(m) => m.id}
          empty="No mailboxes on this domain."
          columns={[
            {
              header: 'Address',
              cell: (m) => m.address ?? `${m.local_part ?? m.id}@${domain.name}`,
            },
            { header: 'Status', cell: (m) => <Badge>{m.status}</Badge> },
            {
              header: 'Quota',
              cell: (m) => (m.quota_bytes ? formatBytes(m.quota_bytes) : 'plan default'),
            },
            {
              header: 'Actions',
              cell: (m) =>
                canWrite ? (
                  <div className="flex gap-2">
                    <Button
                      disabled={action.busy}
                      onClick={() =>
                        void action.run(async () => {
                          const created = await post<{ secret: string }>(
                            `${base}/${m.id}/app-passwords`,
                            { label: 'Webmail' },
                          )
                          setSecret(created.secret)
                        })
                      }
                    >
                      New app password<span className="sr-only"> for {m.address ?? m.id}</span>
                    </Button>
                    <Button
                      tone="danger"
                      disabled={action.busy}
                      onClick={() => {
                        if (window.confirm('Delete this mailbox and its mail?')) {
                          void action
                            .run(async () => {
                              await del(`${base}/${m.id}`)
                            })
                            .then((ok) => {
                              if (ok) list.reload()
                            })
                        }
                      }}
                    >
                      Delete<span className="sr-only"> {m.address ?? m.id}</span>
                    </Button>
                  </div>
                ) : null,
            },
          ]}
        />
      </Card>
    </>
  )
}

export default function MailboxesPage() {
  const canWrite = useAccess('mailboxes') === 'write'
  const domains = useResource<Page<Domain>>('mailbox-domains', (signal) =>
    get<Page<Domain>>('/v1/domains', { limit: 100 }, signal),
  )
  const [domainId, setDomainId] = useState('')
  return (
    <>
      <PageHeader
        title="Users and mailboxes"
        lead="Hosted mailboxes of your verified domains. Aliases and shared mailboxes are managed through the API for now."
      />
      <Loading resource={domains}>
        {(page) => {
          const selected = page.data.find((d) => d.id === domainId) ?? page.data[0]
          if (!selected) return <p>Add a domain first.</p>
          return (
            <>
              <SelectField
                label="Domain"
                value={selected.id}
                onChange={(e) => {
                  setDomainId(e.target.value)
                }}
                options={page.data.map((d) => ({ value: d.id, label: d.name }))}
              />
              <MailboxList key={selected.id} domain={selected} canWrite={canWrite} />
            </>
          )
        }}
      </Loading>
      <SettingsPanel categoryPrefix="mailboxes." title="Mailbox settings" canWrite={canWrite} />
    </>
  )
}
