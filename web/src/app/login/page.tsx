'use client'

import { useRouter } from 'next/navigation'
import { useState } from 'react'
import { AuthLink } from '@/components/auth-card'
import { Button, ErrorNote, Field, Notice, useAction } from '@/components/ui'
import { api, setCsrfToken } from '@/lib/api'
import { useFragmentParam, withInvitation } from '@/lib/fragment'
import { signInWithPasskey, usePasskeysSupported } from '@/lib/passkey'

type LoginAnswer =
  | { mfa_required: false; csrf_token: string }
  | { mfa_required: true; mfa_token: string; totp_available: boolean; passkey_available: boolean }

interface SecondStep {
  token: string
  totp: boolean
  passkey: boolean
}

export default function LoginPage() {
  const router = useRouter()
  const invitation = useFragmentParam('invitation')
  const action = useAction()
  const supported = usePasskeysSupported()
  const [email, setEmail] = useState('')
  const [password, setPassword] = useState('')
  const [code, setCode] = useState('')
  const [second, setSecond] = useState<SecondStep>()

  const done = () => {
    // An invitation link that sent the user here continues where it left off.
    router.replace(invitation ? `/accept-invitation/#token=${encodeURIComponent(invitation)}` : '/')
  }

  function submitPassword() {
    void action.run(async () => {
      const answer = await api<LoginAnswer>('POST', '/console/v1/login', {
        body: { email, password },
      })
      if (answer.mfa_required) {
        setSecond({
          token: answer.mfa_token,
          totp: answer.totp_available,
          passkey: answer.passkey_available,
        })
        return
      }
      setCsrfToken(answer.csrf_token)
      done()
    })
  }

  function submitCode() {
    void action.run(async () => {
      const body =
        code.includes('-') || code.length > 6
          ? { mfa_token: second?.token, recovery_code: code }
          : { mfa_token: second?.token, code }
      const answer = await api<{ csrf_token: string }>('POST', '/console/v1/login/mfa', { body })
      setCsrfToken(answer.csrf_token)
      done()
    })
  }

  function signInPasskey(mfaToken?: string) {
    void action.run(async () => {
      await signInWithPasskey(mfaToken)
      done()
    })
  }

  return (
    <main id="main" className="grid min-h-screen place-items-center bg-black p-6">
      <div className="w-full max-w-md rounded-lg bg-white p-6">
        <div className="mb-4 rounded bg-black p-3">
          <img
            src="/icons/wordmark.png"
            alt="Concord"
            width={200}
            height={76}
            className="mx-auto"
          />
        </div>
        <h1 className="mb-4 text-xl font-bold">Sign in to the console</h1>
        <ErrorNote error={action.error} />
        {second ? (
          <div>
            <p className="mb-3">Confirm it is you with a second step.</p>
            {second.passkey && supported ? (
              <Button
                tone="primary"
                className="mb-4 w-full"
                disabled={action.busy}
                onClick={() => {
                  signInPasskey(second.token)
                }}
              >
                Use a passkey
              </Button>
            ) : null}
            {second.totp ? (
              <form
                onSubmit={(event) => {
                  event.preventDefault()
                  submitCode()
                }}
              >
                <Field
                  label="Authenticator code or recovery code"
                  value={code}
                  onChange={(e) => {
                    setCode(e.target.value)
                  }}
                  autoComplete="one-time-code"
                  required
                />
                <Button type="submit" disabled={action.busy}>
                  Verify code
                </Button>
              </form>
            ) : null}
          </div>
        ) : (
          <>
            {supported ? (
              <Button
                tone="primary"
                className="mb-4 w-full"
                disabled={action.busy}
                onClick={() => {
                  signInPasskey()
                }}
              >
                Sign in with a passkey
              </Button>
            ) : (
              <Notice>This browser does not support passkeys. Sign in with your password.</Notice>
            )}
            <form
              onSubmit={(event) => {
                event.preventDefault()
                submitPassword()
              }}
            >
              <p className="mb-2 text-sm text-neutral-700">
                Or with your email address and password:
              </p>
              <Field
                label="Email address"
                type="email"
                value={email}
                onChange={(e) => {
                  setEmail(e.target.value)
                }}
                autoComplete="username webauthn"
                required
              />
              <Field
                label="Password"
                type="password"
                value={password}
                onChange={(e) => {
                  setPassword(e.target.value)
                }}
                autoComplete="current-password"
                required
              />
              <Button type="submit" disabled={action.busy}>
                Sign in
              </Button>
            </form>
            <p className="mt-4 text-sm">
              <AuthLink href="/forgot-password/">Forgot your password?</AuthLink>
            </p>
            <p className="mt-2 text-sm">
              New here?{' '}
              <AuthLink href={withInvitation('/signup/', invitation)}>Create an account</AuthLink>
            </p>
          </>
        )}
      </div>
    </main>
  )
}
