'use client'

import Link from 'next/link'
import { usePathname, useRouter } from 'next/navigation'
import { Fragment, type ReactNode, useCallback, useEffect, useMemo, useState } from 'react'
import {
  ApiError,
  api,
  getActiveOrg,
  setActiveOrg,
  setCsrfToken,
  setSessionEndedHandler,
} from '@/lib/api'
import { menu, menuFor } from '@/lib/menu'
import { type ConsoleSession, SessionContext } from '@/lib/session'
import type { Organization, SessionResponse } from '@/lib/types'
import { useResource } from '@/lib/use-resource'
import { Button, Card, ErrorNote, Field, Notice, PageHeader, useAction } from './ui'

function Skeleton({ children }: { children: ReactNode }) {
  return (
    <main id="main" className="grid min-h-screen place-items-center p-6">
      {children}
    </main>
  )
}

const restrictions: Record<string, { title: string; text: string }> = {
  MFA_REQUIRED: {
    title: 'This organization requires a second factor',
    text: 'Add a passkey or an authenticator app to continue.',
  },
  SSO_REQUIRED: {
    title: 'This organization requires single sign-on',
    text: 'Sign out, then choose “Sign in with single sign-on”.',
  },
  IP_NOT_ALLOWED: {
    title: 'Your address is not allowed by this organization',
    text: 'Connect from an allowed network. An owner can change the list on the Security page.',
  },
}

function Restricted({ reason }: { reason: string }) {
  const { title, text } = restrictions[reason] ?? {
    title: 'You cannot use this organization now',
    text: reason,
  }
  return (
    <Notice title={title}>
      {text}{' '}
      <Link href="/security/" className="font-medium text-blue-800 underline">
        Go to Security
      </Link>
    </Notice>
  )
}

function CreateOrganization({ onCreated }: { onCreated: () => void }) {
  const [name, setName] = useState('')
  const [slug, setSlug] = useState('')
  const action = useAction()
  return (
    <Skeleton>
      <div className="w-full max-w-lg">
        <PageHeader
          title="Create your organization"
          lead="You are not a member of any organization yet."
        />
        <Card>
          <form
            onSubmit={(event) => {
              event.preventDefault()
              void action
                .run(async () => {
                  await api<Organization>('POST', '/console/v1/orgs', { body: { name, slug } })
                })
                .then((ok) => {
                  if (ok) onCreated()
                })
            }}
          >
            <ErrorNote error={action.error} />
            <Field
              label="Name"
              value={name}
              onChange={(e) => {
                setName(e.target.value)
              }}
              required
            />
            <Field
              label="Short name (slug)"
              value={slug}
              onChange={(e) => {
                setSlug(e.target.value)
              }}
              required
              hint="Lower-case letters, digits and dashes."
            />
            <Button type="submit" tone="primary" disabled={action.busy}>
              Create organization
            </Button>
          </form>
        </Card>
      </div>
    </Skeleton>
  )
}

export function ConsoleShell({ children }: { children: ReactNode }) {
  const router = useRouter()
  const pathname = usePathname()
  const [selectedOrg, setSelectedOrg] = useState<string>()
  const [navOpen, setNavOpen] = useState(false)
  const sessionResource = useResource<SessionResponse>('session', async (signal) => {
    const session = await api<SessionResponse>('GET', '/console/v1/session', { signal })
    setCsrfToken(session.csrf_token)
    return session
  })

  useEffect(() => {
    setSessionEndedHandler(() => {
      router.replace('/login/')
    })
    return () => {
      setSessionEndedHandler(undefined)
    }
  }, [router])

  const signedOut =
    sessionResource.error instanceof ApiError && sessionResource.error.status === 401
  useEffect(() => {
    if (signedOut) router.replace('/login/')
  }, [signedOut, router])

  const { data: session, reload } = sessionResource
  const signOut = useCallback(async () => {
    try {
      await api('POST', '/console/v1/logout')
    } finally {
      setCsrfToken('')
      router.replace('/login/')
    }
  }, [router])

  const value = useMemo<ConsoleSession | undefined>(() => {
    if (!session) return undefined
    // A page outside the console (accepting an invitation) may have chosen one.
    const wanted = selectedOrg ?? getActiveOrg()
    const membership =
      session.memberships.find((m) => m.org_id === wanted) ?? session.memberships[0]
    if (!membership) return undefined
    // Before the pages below render: their effects load `/v1` data for this
    // organization, and effects of children run before the shell's own.
    setActiveOrg(membership.org_id)
    return {
      session,
      membership,
      memberships: session.memberships,
      selectOrg: setSelectedOrg,
      refresh: reload,
      signOut,
    }
  }, [session, selectedOrg, reload, signOut])

  if (signedOut)
    return (
      <Skeleton>
        <p role="status">Redirecting to sign in…</p>
      </Skeleton>
    )
  if (sessionResource.error) {
    return (
      <Skeleton>
        <div className="max-w-lg">
          <ErrorNote error={sessionResource.error} />
        </div>
      </Skeleton>
    )
  }
  if (!session)
    return (
      <Skeleton>
        <p role="status">Loading…</p>
      </Skeleton>
    )
  if (!value) return <CreateOrganization onCreated={reload} />

  const items = menuFor(value.membership.role)
  const here = menu.find((item) =>
    item.href === '/' ? pathname === '/' : pathname.startsWith(item.href),
  )
  const forbidden = here?.access[value.membership.role] === 'none'
  const firstAllowed = items[0]
  // The Security page stays open: it is where the restriction is lifted.
  const restriction = here?.id === 'security' ? undefined : value.membership.access_restriction
  return (
    <SessionContext.Provider value={value}>
      <a
        href="#main"
        className="sr-only focus:not-sr-only focus:absolute focus:z-50 focus:bg-brand-amber focus:p-3 focus:text-black"
      >
        Skip to content
      </a>
      <div className="min-h-screen md:flex">
        <header className="flex items-center justify-between bg-black p-3 text-white md:hidden">
          <span className="font-bold">Concord</span>
          <button
            type="button"
            className="rounded border border-white px-3 py-2 text-sm"
            aria-expanded={navOpen}
            aria-controls="primary-navigation"
            onClick={() => {
              setNavOpen((open) => !open)
            }}
          >
            Menu
          </button>
        </header>
        <nav
          id="primary-navigation"
          aria-label="Console"
          className={`${navOpen ? 'block' : 'hidden'} w-full shrink-0 bg-black p-4 text-white md:block md:w-64`}
        >
          <img
            src="/icons/wordmark.png"
            alt="Concord"
            width={160}
            height={61}
            className="mb-6 hidden md:block"
          />
          <ul className="space-y-1">
            {items.map((item) => {
              const current = item.href === '/' ? pathname === '/' : pathname.startsWith(item.href)
              return (
                <li key={item.id}>
                  <Link
                    href={item.href}
                    aria-current={current ? 'page' : undefined}
                    onClick={() => {
                      setNavOpen(false)
                    }}
                    className={`block rounded px-3 py-2 text-sm ${current ? 'bg-brand-amber font-semibold text-black' : 'text-white hover:bg-neutral-800'}`}
                  >
                    {item.label}
                  </Link>
                </li>
              )
            })}
          </ul>
        </nav>
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center justify-end gap-3 border-b border-neutral-300 bg-white px-6 py-3 text-sm">
            {value.memberships.length > 1 ? (
              <label className="flex items-center gap-2">
                <span>Organization</span>
                <select
                  className="rounded border border-neutral-500 bg-white px-2 py-1"
                  value={value.membership.org_id}
                  onChange={(event) => {
                    setSelectedOrg(event.target.value)
                  }}
                >
                  {value.memberships.map((m) => (
                    <option key={m.org_id} value={m.org_id}>
                      {m.org_id}
                    </option>
                  ))}
                </select>
              </label>
            ) : null}
            <span>{session.user.email}</span>
            <span className="rounded bg-neutral-200 px-2 py-0.5 text-xs font-semibold">
              {value.membership.role}
            </span>
            <Button onClick={() => void signOut()}>Sign out</Button>
          </div>
          <main id="main" className="p-6">
            {restriction ? (
              <Restricted reason={restriction} />
            ) : forbidden ? (
              <Notice title="This page is not part of your role">
                Your role ({value.membership.role}) does not include it.{' '}
                {firstAllowed ? (
                  <Link href={firstAllowed.href} className="font-medium text-blue-800 underline">
                    Go to {firstAllowed.label}
                  </Link>
                ) : null}
              </Notice>
            ) : (
              <Fragment key={value.membership.org_id}>{children}</Fragment>
            )}
          </main>
        </div>
      </div>
    </SessionContext.Provider>
  )
}
