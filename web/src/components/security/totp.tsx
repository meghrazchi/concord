'use client'

import { useState } from 'react'
import { Button, Card, ErrorNote, Field, Notice, useAction } from '@/components/ui'
import { api, setCsrfToken } from '@/lib/api'
import { useSession } from '@/lib/session'

interface Enrollment {
  secret: string
  otpauth_uri: string
}

interface Rotated {
  csrf_token: string
  recovery_codes?: string[]
}

const codeAttributes = { inputMode: 'numeric', autoComplete: 'one-time-code' } as const

function Enroll({ onEnabled }: { onEnabled: (recoveryCodes: string[]) => void }) {
  const [password, setPassword] = useState('')
  const [code, setCode] = useState('')
  const [enrollment, setEnrollment] = useState<Enrollment>()
  const action = useAction()
  if (!enrollment) {
    return (
      <form
        onSubmit={(event) => {
          event.preventDefault()
          void action.run(async () => {
            setEnrollment(
              await api<Enrollment>('POST', '/console/v1/totp/enroll', { body: { password } }),
            )
            setPassword('')
          })
        }}
      >
        <ErrorNote error={action.error} />
        <Field
          label="Password to set up the authenticator app"
          type="password"
          autoComplete="current-password"
          value={password}
          required
          onChange={(e) => {
            setPassword(e.target.value)
          }}
        />
        <Button type="submit" disabled={action.busy}>
          Set up authenticator app
        </Button>
      </form>
    )
  }
  return (
    <form
      onSubmit={(event) => {
        event.preventDefault()
        void action.run(async () => {
          const rotated = await api<Rotated>('POST', '/console/v1/totp/confirm', {
            body: { code },
          })
          setCsrfToken(rotated.csrf_token)
          onEnabled(rotated.recovery_codes ?? [])
        })
      }}
    >
      <ErrorNote error={action.error} />
      <p className="mb-2">
        Add this key to your authenticator app, then enter the code it shows. The key is shown only
        now.
      </p>
      <p className="mb-2">
        <code className="rounded bg-neutral-100 p-2 font-mono break-all">{enrollment.secret}</code>
      </p>
      {enrollment.otpauth_uri.startsWith('otpauth://') ? (
        <p className="mb-3">
          <a className="font-medium text-blue-800 underline" href={enrollment.otpauth_uri}>
            Open in an authenticator app on this device
          </a>
        </p>
      ) : null}
      <Field
        label="Code from the app"
        value={code}
        required
        {...codeAttributes}
        onChange={(e) => {
          setCode(e.target.value)
        }}
      />
      <Button type="submit" tone="primary" disabled={action.busy}>
        Turn on
      </Button>
    </form>
  )
}

function Disable({ onDisabled }: { onDisabled: () => void }) {
  const [password, setPassword] = useState('')
  const [code, setCode] = useState('')
  const action = useAction()
  return (
    <form
      onSubmit={(event) => {
        event.preventDefault()
        void action.run(async () => {
          // Six digits are a code of the app; anything else is a recovery code.
          const entered = code.trim()
          const rotated = await api<Rotated>('POST', '/console/v1/totp/disable', {
            body: /^\d{6}$/.test(entered)
              ? { password, code: entered }
              : { password, recovery_code: entered },
          })
          setCsrfToken(rotated.csrf_token)
          onDisabled()
        })
      }}
    >
      <ErrorNote error={action.error} />
      <Field
        label="Password to turn the authenticator app off"
        type="password"
        autoComplete="current-password"
        value={password}
        required
        onChange={(e) => {
          setPassword(e.target.value)
        }}
      />
      <Field
        label="Code or recovery code"
        autoComplete="one-time-code"
        value={code}
        required
        onChange={(e) => {
          setCode(e.target.value)
        }}
      />
      <Button type="submit" tone="danger" disabled={action.busy}>
        Turn off
      </Button>
    </form>
  )
}

/** Authenticator-app codes (TOTP) as a second sign-in step. */
export function Totp() {
  const { session, refresh } = useSession()
  const [codes, setCodes] = useState<string[]>()
  const enabled = session.user.totp_enabled
  return (
    <Card title="Authenticator app">
      <p className="mb-3 text-neutral-700">
        {enabled
          ? 'On: signing in with your password also asks for a code.'
          : 'Off. An authenticator app gives a second step after your password. Turning it on or off signs out your other sessions.'}
      </p>
      {codes && codes.length > 0 ? (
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
      {enabled ? (
        <Disable
          onDisabled={() => {
            setCodes(undefined)
            refresh()
          }}
        />
      ) : (
        <Enroll
          onEnabled={(recoveryCodes) => {
            setCodes(recoveryCodes)
            refresh()
          }}
        />
      )}
    </Card>
  )
}
