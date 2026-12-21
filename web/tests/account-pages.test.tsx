import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import AcceptInvitationPage from '@/app/accept-invitation/page'
import ForgotPasswordPage from '@/app/forgot-password/page'
import LoginPage from '@/app/login/page'
import ResetPasswordPage from '@/app/reset-password/page'
import SignUpPage from '@/app/signup/page'
import VerifyEmailPage from '@/app/verify-email/page'
import { getActiveOrg } from '@/lib/api'

const replace = vi.fn()
vi.mock('next/navigation', () => ({ useRouter: () => ({ replace }) }))

const answer = (status: number, body?: unknown) =>
  new Response(body === undefined ? null : JSON.stringify(body), { status })
const problem = (status: number, reason: string, detail: string) =>
  answer(status, {
    type: 'about:blank',
    title: reason,
    status,
    reason,
    detail,
    request_id: 'req_1',
  })

interface Call {
  method: string
  path: string
  body: unknown
}

/** Stubs fetch with one answer per "METHOD path"; returns the calls made. */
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
      return Promise.resolve(respond ? respond() : problem(404, 'NOT_FOUND', 'No such route.'))
    }),
  )
  return calls
}

function openWithFragment(fragment: string) {
  window.history.replaceState(null, '', `/page/${fragment}`)
}

beforeEach(() => {
  replace.mockClear()
  openWithFragment('')
})

describe('sign-up page', () => {
  it('posts the address and password, then asks to check the inbox', async () => {
    const calls = stubApi({
      'POST /console/v1/signup': () => answer(202, { status: 'check your inbox' }),
    })
    const user = userEvent.setup()
    render(<SignUpPage />)
    expect(screen.getByText('Use 12 to 128 characters.')).toBeInTheDocument()
    await user.type(screen.getByLabelText('Email address'), 'new@example.test')
    await user.type(screen.getByLabelText('Password'), 'a long enough password')
    await user.click(screen.getByRole('button', { name: 'Create account' }))
    expect(await screen.findByRole('heading', { name: 'Check your inbox' })).toBeInTheDocument()
    expect(calls).toEqual([
      {
        method: 'POST',
        path: '/console/v1/signup',
        body: { email: 'new@example.test', password: 'a long enough password' },
      },
    ])
    expect(screen.getByText(/If the address can be used/)).toBeInTheDocument()
  })

  it('resends the link and never says whether the address has an account', async () => {
    const calls = stubApi({
      'POST /console/v1/signup': () => answer(202, { status: 'check your inbox' }),
      'POST /console/v1/verify-email/resend': () => answer(202, { status: 'check your inbox' }),
    })
    const user = userEvent.setup()
    render(<SignUpPage />)
    await user.type(screen.getByLabelText('Email address'), 'new@example.test')
    await user.type(screen.getByLabelText('Password'), 'a long enough password')
    await user.click(screen.getByRole('button', { name: 'Create account' }))
    await user.click(await screen.findByRole('button', { name: 'Send the link again' }))
    expect(await screen.findByText(/If a link is due/)).toBeInTheDocument()
    expect(calls.at(-1)).toMatchObject({
      path: '/console/v1/verify-email/resend',
      body: { email: 'new@example.test' },
    })
  })

  it('shows a refused sign-up in words and stays on the form', async () => {
    stubApi({
      'POST /console/v1/signup': () =>
        problem(400, 'INVALID_ARGUMENT', 'The password is too short.'),
    })
    const user = userEvent.setup()
    render(<SignUpPage />)
    await user.type(screen.getByLabelText('Email address'), 'new@example.test')
    await user.type(screen.getByLabelText('Password'), 'a long enough password')
    await user.click(screen.getByRole('button', { name: 'Create account' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('The password is too short.')
    expect(screen.getByRole('button', { name: 'Create account' })).toBeInTheDocument()
  })

  it('links to sign-in and keeps an invitation token out of the address bar', () => {
    openWithFragment('#invitation=inv_tok')
    render(<SignUpPage />)
    expect(window.location.hash).toBe('')
    expect(screen.getByRole('link', { name: 'Sign in' })).toHaveAttribute(
      'href',
      '/login#invitation=inv_tok',
    )
  })
})

describe('verify-email page', () => {
  it('confirms with the token of the fragment and clears the fragment', async () => {
    openWithFragment('#token=cv_abc')
    const calls = stubApi({ 'POST /console/v1/verify-email': () => answer(204) })
    const user = userEvent.setup()
    render(<VerifyEmailPage />)
    await screen.findByRole('button', { name: 'Confirm my address' })
    expect(window.location.hash).toBe('')
    expect(window.location.href).not.toContain('cv_abc')
    await user.click(screen.getByRole('button', { name: 'Confirm my address' }))
    expect(await screen.findByText(/Your address is confirmed/)).toBeInTheDocument()
    expect(calls).toEqual([
      { method: 'POST', path: '/console/v1/verify-email', body: { token: 'cv_abc' } },
    ])
    expect(screen.getByRole('link', { name: 'Go to sign in' })).toHaveAttribute('href', '/login')
  })

  it('never reads the token from the query string', async () => {
    window.history.replaceState(null, '', '/verify-email/?token=cv_query')
    render(<VerifyEmailPage />)
    expect(await screen.findByText('This link is incomplete')).toBeInTheDocument()
  })

  it('offers a new link when the token is expired or used', async () => {
    openWithFragment('#token=cv_old')
    const calls = stubApi({
      'POST /console/v1/verify-email': () => problem(400, 'INVALID_ARGUMENT', 'Token expired.'),
      'POST /console/v1/verify-email/resend': () => answer(202, { status: 'check your inbox' }),
    })
    const user = userEvent.setup()
    render(<VerifyEmailPage />)
    await user.click(await screen.findByRole('button', { name: 'Confirm my address' }))
    expect(await screen.findByText('The link did not work')).toBeInTheDocument()
    await user.type(screen.getByLabelText('Email address'), 'me@example.test')
    await user.click(screen.getByRole('button', { name: 'Send a new link' }))
    expect(await screen.findByText(/a new link is on its way/)).toBeInTheDocument()
    expect(calls.at(-1)?.body).toEqual({ email: 'me@example.test' })
  })

  it('offers a new link when there is no token at all', async () => {
    render(<VerifyEmailPage />)
    expect(await screen.findByText('This link is incomplete')).toBeInTheDocument()
    expect(screen.getByLabelText('Email address')).toBeInTheDocument()
  })
})

describe('reset-password page', () => {
  async function fill(user: ReturnType<typeof userEvent.setup>, first: string, second: string) {
    await user.type(await screen.findByLabelText('New password'), first)
    await user.type(screen.getByLabelText('New password again'), second)
  }

  it('sets the new password with the token of the fragment', async () => {
    openWithFragment('#token=cr_abc')
    const calls = stubApi({ 'POST /console/v1/password-reset/complete': () => answer(204) })
    const user = userEvent.setup()
    render(<ResetPasswordPage />)
    await fill(user, 'a long enough password', 'a long enough password')
    expect(window.location.hash).toBe('')
    await user.click(screen.getByRole('button', { name: 'Save password' }))
    expect(await screen.findByText(/Your password is set/)).toBeInTheDocument()
    expect(calls).toEqual([
      {
        method: 'POST',
        path: '/console/v1/password-reset/complete',
        body: { token: 'cr_abc', new_password: 'a long enough password' },
      },
    ])
  })

  it('does not send two passwords that differ', async () => {
    openWithFragment('#token=cr_abc')
    const calls = stubApi({})
    const user = userEvent.setup()
    render(<ResetPasswordPage />)
    await fill(user, 'a long enough password', 'another long password')
    expect(screen.getByText('The two passwords differ.')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Save password' })).toBeDisabled()
    expect(calls).toEqual([])
  })

  it('points to a new link when the token is refused', async () => {
    openWithFragment('#token=cr_old')
    stubApi({
      'POST /console/v1/password-reset/complete': () =>
        problem(400, 'INVALID_ARGUMENT', 'The link is invalid or expired.'),
    })
    const user = userEvent.setup()
    render(<ResetPasswordPage />)
    await fill(user, 'a long enough password', 'a long enough password')
    await user.click(screen.getByRole('button', { name: 'Save password' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('invalid or expired')
    expect(screen.getByRole('link', { name: 'Ask for a new link' })).toHaveAttribute(
      'href',
      '/forgot-password',
    )
  })

  it('asks for a new link without a token', async () => {
    render(<ResetPasswordPage />)
    expect(await screen.findByText('This link is incomplete')).toBeInTheDocument()
  })
})

describe('forgot-password page', () => {
  it('requests the link and answers the same for every address', async () => {
    const calls = stubApi({
      'POST /console/v1/password-reset': () => answer(202, { status: 'check your inbox' }),
    })
    const user = userEvent.setup()
    render(<ForgotPasswordPage />)
    await user.type(screen.getByLabelText('Email address'), 'who@example.test')
    await user.click(screen.getByRole('button', { name: 'Send the link' }))
    expect(await screen.findByText(/If the address has an account/)).toBeInTheDocument()
    expect(calls).toEqual([
      { method: 'POST', path: '/console/v1/password-reset', body: { email: 'who@example.test' } },
    ])
  })

  it('shows a rate limit in words', async () => {
    stubApi({
      'POST /console/v1/password-reset': () => problem(429, 'RATE_LIMITED', 'Try again later.'),
    })
    const user = userEvent.setup()
    render(<ForgotPasswordPage />)
    await user.type(screen.getByLabelText('Email address'), 'who@example.test')
    await user.click(screen.getByRole('button', { name: 'Send the link' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('Try again later.')
  })
})

describe('accept-invitation page', () => {
  const signedIn = () =>
    answer(200, {
      user: { id: 'u1', email: 'invitee@example.test', email_verified: true },
      memberships: [],
      csrf_token: 'csrf_1',
    })

  it('sends a signed-out visitor to sign in or sign up, carrying the token in the fragment only', async () => {
    openWithFragment('#token=ci_abc')
    stubApi({ 'GET /console/v1/session': () => problem(401, 'UNAUTHENTICATED', 'Sign in.') })
    render(<AcceptInvitationPage />)
    const signIn = await screen.findByRole('link', { name: 'Sign in' })
    expect(signIn).toHaveAttribute('href', '/login#invitation=ci_abc')
    expect(screen.getByRole('link', { name: 'Create an account' })).toHaveAttribute(
      'href',
      '/signup#invitation=ci_abc',
    )
    expect(window.location.href).not.toContain('ci_abc')
  })

  it('accepts when signed in, switches to the organization and opens the console', async () => {
    openWithFragment('#token=ci_abc')
    const calls = stubApi({
      'GET /console/v1/session': signedIn,
      'POST /console/v1/invitations/accept': () =>
        answer(200, { org_id: 'org_9', user_id: 'u1', role: 'developer' }),
    })
    const user = userEvent.setup()
    render(<AcceptInvitationPage />)
    expect(await screen.findByText('invitee@example.test')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Join the organization' }))
    await waitFor(() => {
      expect(replace).toHaveBeenCalledWith('/')
    })
    expect(getActiveOrg()).toBe('org_9')
    expect(calls.at(-1)).toMatchObject({
      path: '/console/v1/invitations/accept',
      body: { token: 'ci_abc' },
    })
  })

  it('explains a refused invitation (another address, expired)', async () => {
    openWithFragment('#token=ci_abc')
    stubApi({
      'GET /console/v1/session': signedIn,
      'POST /console/v1/invitations/accept': () =>
        problem(403, 'UNAUTHORIZED_SCOPE', 'The invitation is for another address.'),
    })
    const user = userEvent.setup()
    render(<AcceptInvitationPage />)
    await user.click(await screen.findByRole('button', { name: 'Join the organization' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('for another address')
    expect(replace).not.toHaveBeenCalled()
  })

  it('reports a link without a token', async () => {
    stubApi({ 'GET /console/v1/session': signedIn })
    render(<AcceptInvitationPage />)
    expect(await screen.findByText('This link is incomplete')).toBeInTheDocument()
  })
})

describe('sign-in page', () => {
  async function signIn(user: ReturnType<typeof userEvent.setup>) {
    await user.type(screen.getByLabelText('Email address'), 'invitee@example.test')
    await user.type(screen.getByLabelText('Password'), 'a long enough password')
    await user.click(screen.getByRole('button', { name: /^Sign in$/ }))
  }

  it('links to sign-up and to the password reset', () => {
    render(<LoginPage />)
    expect(screen.getByRole('link', { name: 'Create an account' })).toHaveAttribute(
      'href',
      '/signup',
    )
    expect(screen.getByRole('link', { name: 'Forgot your password?' })).toHaveAttribute(
      'href',
      '/forgot-password',
    )
  })

  it('continues to the invitation after signing in, and clears the fragment', async () => {
    openWithFragment('#invitation=ci_abc')
    stubApi({
      'POST /console/v1/login': () => answer(200, { mfa_required: false, csrf_token: 'c' }),
    })
    const user = userEvent.setup()
    render(<LoginPage />)
    await waitFor(() => {
      expect(window.location.hash).toBe('')
    })
    await signIn(user)
    await waitFor(() => {
      expect(replace).toHaveBeenCalledWith('/accept-invitation/#token=ci_abc')
    })
  })

  it('opens the console after a plain sign-in', async () => {
    stubApi({
      'POST /console/v1/login': () => answer(200, { mfa_required: false, csrf_token: 'c' }),
    })
    const user = userEvent.setup()
    render(<LoginPage />)
    await signIn(user)
    await waitFor(() => {
      expect(replace).toHaveBeenCalledWith('/')
    })
  })
})
