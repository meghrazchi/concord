'use client'

import { useState } from 'react'
import { AuthCard, AuthLink } from '@/components/auth-card'
import { Button, ErrorNote, Field, Notice, useAction } from '@/components/ui'
import { post } from '@/lib/api'
import { useFragmentParam } from '@/lib/fragment'

function ResendForm() {
  const action = useAction()
  const [email, setEmail] = useState('')
  const [sent, setSent] = useState(false)
  if (sent) {
    return (
      <Notice tone="success">If the address needs confirming, a new link is on its way.</Notice>
    )
  }
  return (
    <form
      onSubmit={(event) => {
        event.preventDefault()
        void action
          .run(async () => {
            await post('/console/v1/verify-email/resend', { email })
          })
          .then((ok) => {
            if (ok) setSent(true)
          })
      }}
    >
      <ErrorNote error={action.error} />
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
      <Button type="submit" disabled={action.busy}>
        Send a new link
      </Button>
    </form>
  )
}

export default function VerifyEmailPage() {
  const token = useFragmentParam('token')
  const action = useAction()
  const [done, setDone] = useState(false)

  if (token === undefined) {
    return (
      <AuthCard title="Confirm your address">
        <p role="status">Loading…</p>
      </AuthCard>
    )
  }
  if (done) {
    return (
      <AuthCard title="Address confirmed">
        <Notice tone="success">Your address is confirmed. Sign in to continue.</Notice>
        <AuthLink href="/login/">Go to sign in</AuthLink>
      </AuthCard>
    )
  }
  if (!token) {
    return (
      <AuthCard title="Confirm your address">
        <Notice tone="error" title="This link is incomplete">
          Open the link from the e-mail again, or ask for a new one.
        </Notice>
        <ResendForm />
      </AuthCard>
    )
  }
  if (action.error) {
    return (
      <AuthCard title="Confirm your address">
        <Notice tone="error" title="The link did not work">
          It may have expired or been used already. Ask for a new one.
        </Notice>
        <ResendForm />
      </AuthCard>
    )
  }
  return (
    <AuthCard title="Confirm your address">
      <p className="mb-3">Confirm that this is your address.</p>
      <Button
        tone="primary"
        disabled={action.busy}
        onClick={() => {
          void action
            .run(async () => {
              await post('/console/v1/verify-email', { token })
            })
            .then((ok) => {
              if (ok) setDone(true)
            })
        }}
      >
        Confirm my address
      </Button>
    </AuthCard>
  )
}
