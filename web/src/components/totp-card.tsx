'use client'

import { useState } from 'react'
import { api, setCsrfToken } from '@/lib/api'
import { useSession } from '@/lib/session'
import { Button, Card, ErrorNote, Field, Notice, useAction } from './ui'

/** Turns the authenticator-app second factor on and off. */
export function TotpCard() {
  const { session, refresh } = useSession()
  const enabled = session.user.totp_enabled
  const [password, setPassword] = useState('')
  const [code, setCode] = useState('')
  const [pending, setPending] = useState<{ secret: string; otpauth_uri: string }>()
  const [codes, setCodes] = useState<string[]>()
  const action = useAction()

  function enroll() {
    void action.run(async () => {
      setPending(await api('POST', '/console/v1/totp/enroll', { body: { password } }))
    })
  }

  function confirm() {
    void action
      .run(async () => {
        const answer = await api<{ csrf_token: string; recovery_codes: string[] }>(
          'POST',
          '/console/v1/totp/confirm',
          { body: { code } },
        )
        setCsrfToken(answer.csrf_token)
        setCodes(answer.recovery_codes)
        setPending(undefined)
        setCode('')
      })
      .then((ok) => {
        if (ok) refresh()
      })
  }

  function disable() {
    void action
      .run(async () => {
        const proof = code.includes('-') ? { recovery_code: code } : { code }
        const answer = await api<{ csrf_token: string }>('POST', '/console/v1/totp/disable', {
          body: { password, ...proof },
        })
        setCsrfToken(answer.csrf_token)
        setCode('')
      })
      .then((ok) => {
        if (ok) refresh()
      })
  }

  const passwordField = (
    <Field
      label="Password for the authenticator app"
      type="password"
      autoComplete="current-password"
      value={password}
      onChange={(e) => {
        setPassword(e.target.value)
      }}
      required
    />
  )
  const codeField = (
    <Field
      label={enabled ? 'Code from the app, or a recovery code' : 'Code from the app'}
      autoComplete="one-time-code"
      value={code}
      onChange={(e) => {
        setCode(e.target.value)
      }}
      required
    />
  )

  return (
    <Card title="Authenticator app">
      <ErrorNote error={action.error} />
      {codes ? (
        <Notice tone="success" title="Recovery codes: save them now, they are shown only once">
          <ul className="font-mono">
            {codes.map((c) => (
              <li key={c}>{c}</li>
            ))}
          </ul>
        </Notice>
      ) : null}
      {pending ? (
        <form
          onSubmit={(event) => {
            event.preventDefault()
            confirm()
          }}
        >
          <p className="mb-2 text-neutral-700">
            Add this key to your app, then type the code it shows.{' '}
            <a className="font-medium text-blue-800 underline" href={pending.otpauth_uri}>
              Open in an app on this device
            </a>
          </p>
          <code className="mb-3 block font-mono break-all">{pending.secret}</code>
          {codeField}
          <Button type="submit" tone="primary" disabled={action.busy}>
            Turn on
          </Button>
        </form>
      ) : (
        <form
          onSubmit={(event) => {
            event.preventDefault()
            if (enabled) disable()
            else enroll()
          }}
        >
          <p className="mb-2 text-neutral-700">
            {enabled
              ? 'On: signing in asks for a code. Turning it off signs out your other sessions.'
              : 'Off. A code from an authenticator app is a second step after your password.'}
          </p>
          {passwordField}
          {enabled ? codeField : null}
          <Button type="submit" tone={enabled ? 'danger' : 'primary'} disabled={action.busy}>
            {enabled ? 'Turn off' : 'Set up'}
          </Button>
        </form>
      )}
    </Card>
  )
}
