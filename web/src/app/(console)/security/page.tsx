'use client'

import { useState } from 'react'
import { EraseAccount } from '@/components/danger-zone'
import { DataExport } from '@/components/data-export'
import { SettingsPanel } from '@/components/settings-panel'
import {
  Badge,
  Button,
  Card,
  DataTable,
  ErrorNote,
  Field,
  Loading,
  NotAvailable,
  Notice,
  PageHeader,
  useAction,
} from '@/components/ui'
import { api, setCsrfToken } from '@/lib/api'
import { formatDateTime } from '@/lib/format'
import { usePasskeysSupported, registerPasskey } from '@/lib/passkey'
import { useAccess, useSession } from '@/lib/session'
import type { Passkey, SessionInfo } from '@/lib/types'
import { useResource } from '@/lib/use-resource'

function Passkeys() {
  const supported = usePasskeysSupported()
  const { refresh } = useSession()
  const passkeys = useResource<{ data: Passkey[] }>('passkeys', (signal) =>
    api('GET', '/console/v1/passkeys', { signal }),
  )
  const [name, setName] = useState('')
  const [password, setPassword] = useState('')
  const [codes, setCodes] = useState<string[]>()
  const action = useAction()
  return (
    <Card title="Passkeys">
      <p className="mb-3 text-neutral-700">
        A passkey signs you in with your device and counts as two factors. Adding or removing one
        asks for your password and signs out your other sessions.
      </p>
      <ErrorNote error={action.error} />
      {codes ? (
        <Notice tone="success" title="Recovery codes: save them now, they are shown only once">
          <ul className="font-mono">
            {codes.map((c) => (
              <li key={c}>{c}</li>
            ))}
          </ul>
          <Button
            className="mt-2"
            onClick={() => {
              setCodes(undefined)
            }}
          >
            I have saved them
          </Button>
        </Notice>
      ) : null}
      <Loading resource={passkeys}>
        {(page) => (
          <DataTable
            caption="Passkeys"
            rows={page.data}
            rowKey={(p) => p.id}
            empty="No passkeys yet."
            columns={[
              { header: 'Name', cell: (p) => p.name },
              { header: 'Added', cell: (p) => formatDateTime(p.created_at) },
              { header: 'Last used', cell: (p) => formatDateTime(p.last_used_at) },
              {
                header: 'Warning',
                cell: (p) => (p.clone_suspected_at ? <Badge>clone suspected</Badge> : 'none'),
              },
              {
                header: 'Actions',
                cell: (p) => (
                  <Button
                    tone="danger"
                    disabled={action.busy || password === ''}
                    onClick={() =>
                      void action
                        .run(async () => {
                          const rotated = await api<{ csrf_token: string }>(
                            'POST',
                            `/console/v1/passkeys/${p.id}/remove`,
                            { body: { password } },
                          )
                          setCsrfToken(rotated.csrf_token)
                        })
                        .then((ok) => {
                          if (ok) {
                            passkeys.reload()
                            refresh()
                          }
                        })
                    }
                  >
                    Remove<span className="sr-only"> {p.name}</span>
                  </Button>
                ),
              },
            ]}
          />
        )}
      </Loading>
      <form
        className="mt-4"
        onSubmit={(event) => {
          event.preventDefault()
          void action
            .run(async () => {
              const added = await registerPasskey(password, name)
              if (added.recovery_codes) setCodes(added.recovery_codes)
              setName('')
            })
            .then((ok) => {
              if (ok) {
                passkeys.reload()
                refresh()
              }
            })
        }}
      >
        <Field
          label="Current password"
          type="password"
          autoComplete="current-password"
          value={password}
          onChange={(e) => {
            setPassword(e.target.value)
          }}
          required
          hint="Needed to add or remove a passkey."
        />
        <Field
          label="Name for the new passkey"
          value={name}
          onChange={(e) => {
            setName(e.target.value)
          }}
          required
        />
        <Button type="submit" tone="primary" disabled={action.busy || !supported}>
          Add a passkey
        </Button>
        {supported ? null : <p className="mt-2 text-sm">This browser does not support passkeys.</p>}
      </form>
    </Card>
  )
}

function Sessions() {
  const sessions = useResource<{ data: SessionInfo[] }>('sessions', (signal) =>
    api('GET', '/console/v1/sessions', { signal }),
  )
  const action = useAction()
  return (
    <Card title="Active sessions">
      <ErrorNote error={action.error} />
      <Loading resource={sessions}>
        {(page) => (
          <DataTable
            caption="Active sessions"
            rows={page.data}
            rowKey={(s) => s.id}
            columns={[
              {
                header: 'Browser',
                cell: (s) => <span className="break-all">{s.user_agent ?? 'unknown'}</span>,
              },
              { header: 'Last seen', cell: (s) => formatDateTime(s.last_seen_at) },
              { header: 'Second factor', cell: (s) => (s.mfa ? 'yes' : 'no') },
              {
                header: 'Actions',
                cell: (s) =>
                  s.current ? (
                    <Badge>active</Badge>
                  ) : (
                    <Button
                      disabled={action.busy}
                      onClick={() =>
                        void action
                          .run(async () => {
                            await api('DELETE', `/console/v1/sessions/${s.id}`)
                          })
                          .then((ok) => {
                            if (ok) sessions.reload()
                          })
                      }
                    >
                      End session<span className="sr-only"> {s.user_agent ?? s.id}</span>
                    </Button>
                  ),
              },
            ]}
          />
        )}
      </Loading>
    </Card>
  )
}

export default function SecurityPage() {
  const access = useAccess('security')
  const { membership } = useSession()
  const organizationWide = membership.role !== 'mailbox_user'
  return (
    <>
      <PageHeader
        title="Security"
        lead="Your passkeys and sessions. Sign-in is protected by passkeys, with a password and an optional second step."
      />
      <Passkeys />
      <Sessions />
      {organizationWide ? (
        <SettingsPanel
          categoryPrefix="security."
          title="Organization security settings"
          canWrite={access === 'write'}
        />
      ) : null}
      <Card title="Export your data">
        <p className="mb-3">
          A ZIP of your account, sessions and your own actions in this organization.
        </p>
        <DataExport subject="user" />
      </Card>
      <Card title="Erase your account">
        <EraseAccount
          onErased={() => {
            window.location.assign('/login/')
          }}
        />
      </Card>
      <NotAvailable title="SSO and the IP allowlist">
        Single sign-on and an IP allowlist are designed but not built. Authenticator-app (TOTP)
        enrollment is available through the API.
      </NotAvailable>
    </>
  )
}
