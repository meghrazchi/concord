'use client'

import { useRouter } from 'next/navigation'
import { useEffect, useState } from 'react'
import { AuthCard, AuthLink } from '@/components/auth-card'
import { Button, ErrorNote, Notice, useAction } from '@/components/ui'
import { ApiError, api, post, setActiveOrg, setCsrfToken } from '@/lib/api'
import { useFragmentParam, withInvitation } from '@/lib/fragment'
import type { Membership, SessionResponse } from '@/lib/types'

type Who = { state: 'unknown' } | { state: 'signed-out' } | { state: 'signed-in'; email: string }

export default function AcceptInvitationPage() {
  const router = useRouter()
  const token = useFragmentParam('token')
  const action = useAction()
  const [who, setWho] = useState<Who>({ state: 'unknown' })
  const [sessionError, setSessionError] = useState<unknown>()

  useEffect(() => {
    const controller = new AbortController()
    api<SessionResponse>('GET', '/console/v1/session', { signal: controller.signal })
      .then((session) => {
        setCsrfToken(session.csrf_token)
        setWho({ state: 'signed-in', email: session.user.email })
      })
      .catch((failure: unknown) => {
        if (failure instanceof DOMException && failure.name === 'AbortError') return
        if (failure instanceof ApiError && failure.status === 401) setWho({ state: 'signed-out' })
        else setSessionError(failure)
      })
    return () => {
      controller.abort()
    }
  }, [])

  if (token === undefined || (who.state === 'unknown' && !sessionError)) {
    return (
      <AuthCard title="Accept an invitation">
        <p role="status">Loading…</p>
      </AuthCard>
    )
  }
  if (sessionError) {
    return (
      <AuthCard title="Accept an invitation">
        <ErrorNote error={sessionError} />
      </AuthCard>
    )
  }
  if (!token) {
    return (
      <AuthCard title="Accept an invitation">
        <Notice tone="error" title="This link is incomplete">
          Open the link from the invitation e-mail again.
        </Notice>
      </AuthCard>
    )
  }
  if (who.state === 'signed-out') {
    return (
      <AuthCard title="Accept an invitation">
        <p className="mb-3">
          Sign in, or create an account, with the address the invitation was sent to. You will come
          back here to join.
        </p>
        <p className="mb-2">
          <AuthLink href={withInvitation('/login/', token)}>Sign in</AuthLink>
        </p>
        <p>
          <AuthLink href={withInvitation('/signup/', token)}>Create an account</AuthLink>
        </p>
      </AuthCard>
    )
  }
  if (who.state !== 'signed-in') return null
  return (
    <AuthCard title="Accept an invitation">
      <p className="mb-3">
        You are signed in as <strong>{who.email}</strong>. The invitation works only for the address
        it was sent to.
      </p>
      <ErrorNote error={action.error} />
      <Button
        tone="primary"
        disabled={action.busy}
        onClick={() => {
          void action.run(async () => {
            const membership = await post<Membership>('/console/v1/invitations/accept', {
              token,
            })
            setActiveOrg(membership.org_id)
            router.replace('/')
          })
        }}
      >
        Join the organization
      </Button>
    </AuthCard>
  )
}
