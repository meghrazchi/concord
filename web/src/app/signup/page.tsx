'use client'

import { useState } from 'react'
import { AuthCard, AuthLink } from '@/components/auth-card'
import { Button, ErrorNote, Field, Notice, useAction } from '@/components/ui'
import { post } from '@/lib/api'
import { useFragmentParam, withInvitation } from '@/lib/fragment'
import { passwordMaxLength, passwordMinLength, passwordRule } from '@/lib/password-rule'

export default function SignUpPage() {
  const invitation = useFragmentParam('invitation')
  const signUp = useAction()
  const resend = useAction()
  const [email, setEmail] = useState('')
  const [password, setPassword] = useState('')
  const [sent, setSent] = useState(false)
  const [resent, setResent] = useState(false)

  if (sent) {
    return (
      <AuthCard title="Check your inbox">
        <p className="mb-3">
          If the address can be used, a link to confirm it is on its way. Open the link, then sign
          in. It may take a minute to arrive.
        </p>
        {invitation ? (
          <p className="mb-3">
            After you confirmed your address, open the invitation e-mail again to join the
            organization.
          </p>
        ) : null}
        <ErrorNote error={resend.error} />
        {resent ? <Notice tone="success">If a link is due, a new one was sent.</Notice> : null}
        <div className="flex flex-wrap items-center gap-3">
          <Button
            disabled={resend.busy}
            onClick={() => {
              void resend
                .run(async () => {
                  await post('/console/v1/verify-email/resend', { email })
                })
                .then((ok) => {
                  setResent(ok)
                })
            }}
          >
            Send the link again
          </Button>
          <AuthLink href={withInvitation('/login/', invitation)}>Go to sign in</AuthLink>
        </div>
      </AuthCard>
    )
  }

  return (
    <AuthCard title="Create an account">
      <ErrorNote error={signUp.error} />
      <form
        onSubmit={(event) => {
          event.preventDefault()
          void signUp
            .run(async () => {
              await post('/console/v1/signup', { email, password })
            })
            .then((ok) => {
              if (ok) setSent(true)
            })
        }}
      >
        <Field
          label="Email address"
          type="email"
          value={email}
          onChange={(e) => {
            setEmail(e.target.value)
          }}
          autoComplete="username"
          required
        />
        <Field
          label="Password"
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
        <Button type="submit" tone="primary" disabled={signUp.busy}>
          Create account
        </Button>
      </form>
      <p className="mt-4 text-sm">
        Already have an account?{' '}
        <AuthLink href={withInvitation('/login/', invitation)}>Sign in</AuthLink>
      </p>
    </AuthCard>
  )
}
