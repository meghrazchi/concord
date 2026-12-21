'use client'

import { useState } from 'react'
import { AuthCard, AuthLink } from '@/components/auth-card'
import { Button, ErrorNote, Field, Notice, useAction } from '@/components/ui'
import { post } from '@/lib/api'

export default function ForgotPasswordPage() {
  const action = useAction()
  const [email, setEmail] = useState('')
  const [sent, setSent] = useState(false)
  return (
    <AuthCard title="Reset your password">
      {sent ? (
        <Notice tone="success" title="Check your inbox">
          If the address has an account, a link to choose a new password is on its way. It works for
          30 minutes.
        </Notice>
      ) : (
        <>
          <ErrorNote error={action.error} />
          <form
            onSubmit={(event) => {
              event.preventDefault()
              void action
                .run(async () => {
                  await post('/console/v1/password-reset', { email })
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
            <Button type="submit" tone="primary" disabled={action.busy}>
              Send the link
            </Button>
          </form>
        </>
      )}
      <p className="mt-4 text-sm">
        <AuthLink href="/login/">Back to sign in</AuthLink>
      </p>
    </AuthCard>
  )
}
