'use client'

import Link from 'next/link'
import { usePathname, useRouter } from 'next/navigation'
import { type ReactNode, useCallback, useEffect, useMemo, useState } from 'react'
import { ApiError, api, setCsrfToken, setSessionEndedHandler } from '@/lib/api'
import { menu, visibleMenus } from '@/lib/menu'
import { type StaffSession, SessionContext } from '@/lib/session'
import type { SessionView } from '@/lib/types'
import { useResource } from '@/lib/use-resource'
import { Button, ErrorNote, Notice, PageHeader, useAction } from './ui'

/**
 * What the first screen says before and after the session is known. It is part
 * of the prerendered page, so the largest text of the page is painted with the
 * first paint (Lighthouse's largest contentful paint) and the signed-out screen
 * replaces it without a bigger repaint.
 */
function Intro() {
  return (
    <p className="mb-4 text-neutral-800">
      The staff console works only through your access proxy. Re-authenticate through it, then start
      a staff session: the console asks the backend for a session for the identity the proxy
      asserts. If the proxy does not vouch for a staff identity, the console refuses.
    </p>
  )
}

function Centered({ children }: { children: ReactNode }) {
  return (
    <main id="main" className="grid min-h-screen place-items-center p-6">
      <div className="w-full max-w-lg">{children}</div>
    </main>
  )
}

/**
 * The screen before the staff session is known (`because` is undefined) and
 * when there is none: the first visit, an expired session or after signing
 * out. The identity itself comes from the access proxy (Zero Trust) in front of
 * this console; the button only asks the backend to start a session for the
 * identity the proxy asserts. One component for both states, so the prerendered
 * text stays the same elements when the session turns out to be missing: the
 * largest text of the page is painted with the first paint and does not move
 * (Lighthouse's largest contentful paint).
 */
function SessionGate({ because, onSignedIn }: { because?: string; onSignedIn: () => void }) {
  const action = useAction()
  return (
    <Centered>
      <PageHeader
        title={because === undefined ? 'Concord staff console' : 'You are signed out'}
        lead={because ?? 'Checking your staff session…'}
      />
      <ErrorNote error={action.error} />
      <Intro />
      {because === undefined ? null : (
        <Button
          tone="primary"
          disabled={action.busy}
          onClick={() => {
            void action
              .run(async () => {
                await api('POST', '/session', { establishesSession: true })
              })
              .then((ok) => {
                if (ok) onSignedIn()
              })
          }}
        >
          Start a staff session
        </Button>
      )}
    </Centered>
  )
}

export function StaffShell({ children }: { children: ReactNode }) {
  const pathname = usePathname()
  const router = useRouter()
  const [navOpen, setNavOpen] = useState(false)
  const [endedBecause, setEndedBecause] = useState<string>()
  const sessionResource = useResource<SessionView>('session', async (signal) => {
    const session = await api<SessionView>('GET', '/session', { signal, establishesSession: true })
    setCsrfToken(session.csrf_token)
    return session
  })
  const { data: session, reload } = sessionResource

  useEffect(() => {
    setSessionEndedHandler(() => {
      setCsrfToken('')
      setEndedBecause('Your staff session ended or expired.')
    })
    return () => {
      setSessionEndedHandler(undefined)
    }
  }, [])

  const signOut = useCallback(async () => {
    try {
      await api('DELETE', '/session')
    } finally {
      setCsrfToken('')
      setEndedBecause(
        'You signed out of the console. Your access proxy may still hold your identity.',
      )
    }
  }, [])

  const value = useMemo<StaffSession | undefined>(() => {
    if (!session) return undefined
    return {
      session,
      menus: visibleMenus(session.role, session.menus),
      can: (permission) => session.permissions.includes(permission),
      signOut,
    }
  }, [session, signOut])

  // The landing page is the Dashboard; a role without it lands on its first menu.
  const landingHref =
    session && pathname === '/' && !value?.menus.some((item) => item.id === 'dashboard')
      ? value?.menus[0]?.href
      : undefined
  useEffect(() => {
    if (landingHref) router.replace(landingHref)
  }, [landingHref, router])

  const lost = sessionResource.error instanceof ApiError && sessionResource.error.status === 401
  if (endedBecause || lost) {
    return (
      <SessionGate
        because={endedBecause ?? 'There is no staff session in this browser.'}
        onSignedIn={() => {
          setEndedBecause(undefined)
          reload()
        }}
      />
    )
  }
  if (sessionResource.error) {
    return (
      <Centered>
        <ErrorNote error={sessionResource.error} />
        <Button onClick={reload}>Try again</Button>
      </Centered>
    )
  }
  if (!value || !session || landingHref) {
    return <SessionGate onSignedIn={reload} />
  }

  const here = menu.find((item) => item.href === pathname)
  const forbidden = here !== undefined && !value.menus.some((item) => item.id === here.id)
  const first = value.menus[0]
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
          <span className="font-bold">Concord staff</span>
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
          aria-label="Staff console"
          className={`${navOpen ? 'block' : 'hidden'} w-full shrink-0 bg-black p-4 text-white md:block md:w-64`}
        >
          <p className="mb-6 hidden text-lg font-bold md:block">Concord staff</p>
          <ul className="space-y-1">
            {value.menus.map((item) => {
              const current = item.href === pathname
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
            <span>{session.staff_id}</span>
            <span className="rounded bg-neutral-200 px-2 py-0.5 text-xs font-semibold">
              {session.role}
            </span>
            <Button onClick={() => void signOut()}>Sign out</Button>
          </div>
          <main id="main" className="p-6">
            {forbidden ? (
              <Notice title="This page is not part of your role">
                Your role ({session.role}) does not include it.{' '}
                {first ? (
                  <Link href={first.href} className="font-medium text-blue-800 underline">
                    Go to {first.label}
                  </Link>
                ) : null}
              </Notice>
            ) : (
              children
            )}
          </main>
        </div>
      </div>
    </SessionContext.Provider>
  )
}
