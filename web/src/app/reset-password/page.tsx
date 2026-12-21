'use client'

import { useState } from 'react'
import { AuthCard, AuthLink } from '@/components/auth-card'
import { Button, ErrorNote, Field, Notice, useAction } from '@/components/ui'
import { post } from '@/lib/api'
import { useFragmentParam } from '@/lib/fragment'
import { passwordMaxLength, passwordMinLength, passwordRule } from '@/lib/password-rule'

export default function ResetPasswordPage() {
  const token = useFragmentParam('token')
  const action = useAction()
  const [password, setPassword] = useState('')
  const [repeat, setRepeat] = useState('')
  const [done, setDone] = useState(false)
  const mismatch = repeat !== '' && repeat !== password

  if (token === undefined) {
    return (
      <AuthCard title="Choose a password">
        <p role="status">Loading…</p>
      </AuthCard>
    )
  }
  if (done) {
    return (
      <AuthCard title="Password saved">
        <Notice tone="success">Your password is set. Sign in with it.</Notice>
        <AuthLink href="/login/">Go to sign in</AuthLink>
      </AuthCard>
    )
  }
  if (!token) {
    return (
      <AuthCard title="Choose a password">
        <Notice tone="error" title="This link is incomplete">
          Open the link from the e-mail again, or ask for a new one.
        </Notice>
        <AuthLink href="/forgot-password/">Ask for a new link</AuthLink>
      </AuthCard>
    )
  }
  return (
    <AuthCard title="Choose your password">
      <p className="mb-3 text-sm text-neutral-700">
        This also confirms your address if you have not done so yet.
      </p>
      <ErrorNote error={action.error} />
      {action.error ? (
        <p className="mb-3 text-sm">
          The link may have expired or been used.{' '}
          <AuthLink href="/forgot-password/">Ask for a new link</AuthLink>
        </p>
      ) : null}
      <form
        onSubmit={(event) => {
          event.preventDefault()
          if (mismatch || repeat === '') return
          void action
            .run(async () => {
              await post('/console/v1/password-reset/complete', {
                token,
                new_password: password,
              })
            })
            .then((ok) => {
              if (ok) setDone(true)
            })
        }}
      >
        <Field
          label="New password"
          type="password"
          value={password}
          onChange={(e) => {
            setPassword(e.target.value)
          }}
          autoComplete="new-password"
          minLength={passwordMinLength}
          maxLength={passwordMaxLength}
          hint={passwordRule}
          required
        />
        <Field
          label="New password again"
          type="password"
          value={repeat}
          onChange={(e) => {
            setRepeat(e.target.value)
          }}
          autoComplete="new-password"
          aria-invalid={mismatch}
          hint={mismatch ? 'The two passwords differ.' : undefined}
          required
        />
        <Button type="submit" tone="primary" disabled={action.busy || mismatch}>
          Save password
        </Button>
      </form>
    </AuthCard>
  )
}
