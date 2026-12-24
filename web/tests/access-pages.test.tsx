import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import LoginPage from '@/app/login/page'
import { AccessRulesCard } from '@/components/access-rules-card'
import { SsoCard } from '@/components/sso-card'
import { TotpCard } from '@/components/totp-card'
import { SessionContext, type ConsoleSession } from '@/lib/session'

vi.mock('next/navigation', () => ({ useRouter: () => ({ replace: vi.fn() }) }))

const answer = (status: number, body?: unknown) =>
  new Response(body === undefined ? null : JSON.stringify(body), { status })

interface Call {
  method: string
  path: string
  body: unknown
}

function stubApi(answers: Record<string, () => Response>): Call[] {
  const calls: Call[] = []
  vi.stubGlobal(
    'fetch',
    vi.fn((path: string, init: RequestInit) => {
      const method = init.method ?? 'GET'
      calls.push({
        method,
        path,
        body: typeof init.body === 'string' ? JSON.parse(init.body) : undefined,
      })
      const respond = answers[`${method} ${path}`]
      return Promise.resolve(
        respond ? respond() : answer(404, { reason: 'NOT_FOUND', detail: 'No such route.' }),
      )
    }),
  )
  return calls
}

const setting = (key: string, value: unknown) => ({ key, value, editable: true, type: 'bool' })

beforeEach(() => {
  window.history.replaceState(null, '', '/login/')
})

describe('single sign-on on the sign-in page', () => {
  it('starts the sign-in for the typed address', async () => {
    const calls = stubApi({
      'POST /console/v1/sso/start': () =>
        answer(200, { authorization_url: 'https://idp.example/authorize' }),
    })
    const assign = vi.fn()
    vi.stubGlobal('location', { search: '', hash: '', pathname: '/login/', assign })
    const user = userEvent.setup()
    render(<LoginPage />)
    const button = screen.getByRole('button', { name: 'Sign in with single sign-on' })
    expect(button).toBeDisabled()
    await user.type(screen.getByLabelText('Email address'), 'ada@corp.example')
    await user.click(button)
    await waitFor(() => {
      expect(assign).toHaveBeenCalledWith('https://idp.example/authorize')
    })
    expect(calls[0]?.body).toEqual({ email: 'ada@corp.example' })
    vi.unstubAllGlobals()
  })

  it('explains a refused answer', async () => {
    window.history.replaceState(null, '', '/login/?sso_error=UNAUTHENTICATED')
    render(<LoginPage />)
    expect(await screen.findByText(/Single sign-on did not work/)).toBeInTheDocument()
  })
})

describe('access rules', () => {
  it('saves a toggle and the allowlist', async () => {
    const calls = stubApi({
      'GET /v1/settings?limit=100': () =>
        answer(200, {
          data: [
            setting('security.mfa_required', true),
            setting('security.sso_required', false),
            setting('security.ip_allowlist', 'any'),
          ],
        }),
      'PATCH /v1/settings/security.sso_required': () => answer(200, {}),
      'PATCH /v1/settings/security.ip_allowlist': () => answer(200, {}),
    })
    const user = userEvent.setup()
    render(<AccessRulesCard canWrite />)
    await user.click(await screen.findByRole('checkbox', { name: /Require single sign-on/ }))
    await waitFor(() => {
      expect(calls).toContainEqual({
        method: 'PATCH',
        path: '/v1/settings/security.sso_required',
        body: { value: true },
      })
    })
    const field = await screen.findByLabelText('Allowed IP addresses')
    await user.clear(field)
    await user.type(field, '198.51.100.0/24')
    await user.click(screen.getByRole('button', { name: 'Save allowlist' }))
    await waitFor(() => {
      expect(calls).toContainEqual({
        method: 'PATCH',
        path: '/v1/settings/security.ip_allowlist',
        body: { value: '198.51.100.0/24' },
      })
    })
  })
})

describe('single sign-on settings', () => {
  it('shows the redirect URI and saves a provider', async () => {
    const calls = stubApi({
      'GET /console/v1/orgs/org_1/sso': () =>
        answer(200, { config: null, redirect_uri: 'https://console.example/cb' }),
      'PUT /console/v1/orgs/org_1/sso': () => answer(200, {}),
    })
    const user = userEvent.setup()
    render(<SsoCard orgId="org_1" />)
    expect(await screen.findByText('https://console.example/cb')).toBeInTheDocument()
    await user.type(screen.getByLabelText('Issuer URL'), 'https://idp.example')
    await user.type(screen.getByLabelText('Client ID'), 'concord')
    await user.type(screen.getByLabelText('Client secret'), 's3cret')
    await user.type(screen.getByLabelText('E-mail domain'), 'corp.example')
    await user.click(screen.getByRole('button', { name: 'Save single sign-on' }))
    await waitFor(() => {
      expect(calls.find((c) => c.method === 'PUT')?.body).toMatchObject({
        issuer: 'https://idp.example',
        email_domain: 'corp.example',
        default_role: 'developer',
        enabled: true,
      })
    })
  })
})

describe('authenticator app', () => {
  it('enrolls and shows the recovery codes once', async () => {
    stubApi({
      'POST /console/v1/totp/enroll': () =>
        answer(200, { secret: 'ABCDEF', otpauth_uri: 'otpauth://totp/x' }),
      'POST /console/v1/totp/confirm': () =>
        answer(200, { csrf_token: 't', recovery_codes: ['aaaaa-bbbbb'] }),
    })
    const refresh = vi.fn()
    const session = { session: { user: { totp_enabled: false } }, refresh }
    const user = userEvent.setup()
    render(
      <SessionContext.Provider value={session as unknown as ConsoleSession}>
        <TotpCard />
      </SessionContext.Provider>,
    )
    await user.type(screen.getByLabelText('Password for the authenticator app'), 'a password')
    await user.click(screen.getByRole('button', { name: 'Set up' }))
    expect(await screen.findByText('ABCDEF')).toBeInTheDocument()
    await user.type(screen.getByLabelText('Code from the app'), '123456')
    await user.click(screen.getByRole('button', { name: 'Turn on' }))
    expect(await screen.findByText('aaaaa-bbbbb')).toBeInTheDocument()
    expect(refresh).toHaveBeenCalled()
  })
})
