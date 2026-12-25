'use client'

import { useState } from 'react'
import { api } from '@/lib/api'
import { useResource } from '@/lib/use-resource'
import { Button, Card, ErrorNote, Field, Loading, SelectField, useAction } from './ui'

interface SsoConfig {
  issuer: string
  client_id: string
  email_domain: string
  default_role: string
  enabled: boolean
  trust_idp_mfa: boolean
}

interface SsoAnswer {
  config: SsoConfig | null
  redirect_uri: string
}

const roles = ['developer', 'marketer', 'admin', 'mailbox_user'].map((role) => ({
  value: role,
  label: role,
}))

function SsoForm({
  path,
  config,
  onChange,
}: {
  path: string
  config: SsoConfig | null
  onChange: () => void
}) {
  const [draft, setDraft] = useState<SsoConfig & { client_secret: string }>({
    issuer: config?.issuer ?? '',
    client_id: config?.client_id ?? '',
    client_secret: '',
    email_domain: config?.email_domain ?? '',
    default_role: config?.default_role ?? 'developer',
    enabled: config?.enabled ?? true,
    trust_idp_mfa: config?.trust_idp_mfa ?? false,
  })
  const action = useAction()
  const text = (name: 'issuer' | 'client_id' | 'client_secret' | 'email_domain') => ({
    value: draft[name],
    onChange: (event: { target: { value: string } }) => {
      setDraft({ ...draft, [name]: event.target.value })
    },
  })
  const check = (name: 'enabled' | 'trust_idp_mfa', label: string) => (
    <label className="mb-3 flex items-center gap-2">
      <input
        type="checkbox"
        className="size-5"
        checked={draft[name]}
        onChange={(event) => {
          setDraft({ ...draft, [name]: event.target.checked })
        }}
      />
      <span>{label}</span>
    </label>
  )
  const send = (request: () => Promise<unknown>) =>
    void action
      .run(async () => {
        await request()
      })
      .then((ok) => {
        if (ok) onChange()
      })
  return (
    <form
      onSubmit={(event) => {
        event.preventDefault()
        send(() => api('PUT', path, { body: draft }))
      }}
    >
      <ErrorNote error={action.error} />
      <Field label="Issuer URL" type="url" required {...text('issuer')} />
      <Field label="Client ID" required {...text('client_id')} />
      <Field
        label="Client secret"
        type="password"
        autoComplete="off"
        required={!config}
        hint={config ? 'Leave empty to keep the stored secret.' : undefined}
        {...text('client_secret')}
      />
      <Field
        label="E-mail domain"
        hint="A verified domain of this organization."
        required
        {...text('email_domain')}
      />
      <SelectField
        label="Role of new members"
        options={roles}
        value={draft.default_role}
        onChange={(event) => {
          setDraft({ ...draft, default_role: event.target.value })
        }}
      />
      {check('enabled', 'Single sign-on is on')}
      {check('trust_idp_mfa', 'The identity provider always asks for a second factor')}
      <div className="flex gap-2">
        <Button type="submit" tone="primary" disabled={action.busy}>
          Save single sign-on
        </Button>
        {config ? (
          <Button
            tone="danger"
            disabled={action.busy}
            onClick={() => {
              send(() => api('DELETE', path))
            }}
          >
            Remove
          </Button>
        ) : null}
      </div>
    </form>
  )
}

/** The organization's OpenID Connect provider (owners). */
export function SsoCard({ orgId }: { orgId: string }) {
  const path = `/console/v1/orgs/${orgId}/sso`
  const resource = useResource<SsoAnswer>(`sso:${orgId}`, (signal) => api('GET', path, { signal }))
  return (
    <Card title="Single sign-on (OpenID Connect)">
      <Loading resource={resource}>
        {(answer) => (
          <>
            <p className="mb-3 text-neutral-700">
              Register this redirect URI at your identity provider:{' '}
              <code className="font-mono break-all">{answer.redirect_uri}</code>
            </p>
            <SsoForm
              key={JSON.stringify(answer.config)}
              path={path}
              config={answer.config}
              onChange={resource.reload}
            />
          </>
        )}
      </Loading>
    </Card>
  )
}
