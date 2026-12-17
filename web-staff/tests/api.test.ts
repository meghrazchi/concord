import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
  ApiError,
  api,
  post,
  put,
  setCsrfToken,
  setSessionEndedHandler,
  withQuery,
} from '@/lib/api'

function respond(status: number, body?: unknown) {
  return vi.fn().mockImplementation(() =>
    Promise.resolve(
      new Response(body === undefined ? null : JSON.stringify(body), {
        status,
        headers: { 'Content-Type': 'application/json' },
      }),
    ),
  )
}

function lastCall(fetchMock: ReturnType<typeof vi.fn>): { url: string; init: RequestInit } {
  const [url, init] = fetchMock.mock.calls.at(-1) as [string, RequestInit]
  return { url, init }
}

describe('the staff API client', () => {
  beforeEach(() => {
    setCsrfToken('csrf_token_1')
  })
  afterEach(() => {
    setCsrfToken('')
    setSessionEndedHandler(undefined)
  })

  it('sends the CSRF header on every unsafe request and never on a read', async () => {
    const fetchMock = respond(200, {})
    vi.stubGlobal('fetch', fetchMock)
    await api('GET', '/organizations/org_1/settings')
    expect(lastCall(fetchMock).init.headers).not.toHaveProperty('X-Concord-CSRF')
    await post('/organizations/org_1/resume', { reason: 'r', ticket: 't' })
    expect(lastCall(fetchMock).init.headers).toMatchObject({ 'X-Concord-CSRF': 'csrf_token_1' })
    await put('/platform/settings/a.b', { value: 1 })
    expect(lastCall(fetchMock).init.headers).toMatchObject({ 'X-Concord-CSRF': 'csrf_token_1' })
    await api('DELETE', '/session')
    expect(lastCall(fetchMock).init.headers).toMatchObject({ 'X-Concord-CSRF': 'csrf_token_1' })
  })

  it('stays on the staff prefix, same origin, with the cookie and without cache or referrer', async () => {
    const fetchMock = respond(200, {})
    vi.stubGlobal('fetch', fetchMock)
    await api('GET', '/domain-disputes', { query: { status: 'open', page_token: '' } })
    const { url, init } = lastCall(fetchMock)
    expect(url).toBe('/admin/v1/domain-disputes?status=open')
    expect(init).toMatchObject({
      credentials: 'same-origin',
      cache: 'no-store',
      referrerPolicy: 'no-referrer',
    })
  })

  it('sends JSON bodies and returns undefined for 204', async () => {
    const fetchMock = respond(204)
    vi.stubGlobal('fetch', fetchMock)
    await expect(post('/x', { a: 1 })).resolves.toBeUndefined()
    const { init } = lastCall(fetchMock)
    expect(init.body).toBe('{"a":1}')
    expect(init.headers).toMatchObject({ 'Content-Type': 'application/json' })
  })

  it('turns a problem document into an ApiError with the reason, field and request ID', async () => {
    vi.stubGlobal(
      'fetch',
      respond(400, {
        reason: 'INVALID_ARGUMENT',
        detail: 'reason is required',
        field: 'reason',
        request_id: 'req_1',
      }),
    )
    const failure = await post('/x', {}).catch((error: unknown) => error)
    expect(failure).toBeInstanceOf(ApiError)
    expect(failure).toMatchObject({
      status: 400,
      reason: 'INVALID_ARGUMENT',
      message: 'reason is required',
      field: 'reason',
      requestId: 'req_1',
    })
  })

  it('keeps a generic message when the error body is not a problem document', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response('<html>', { status: 502 })))
    await expect(api('GET', '/x')).rejects.toMatchObject({ status: 502, reason: 'UNKNOWN' })
  })

  it('reports a lost session once per 401, except for the call that starts a session', async () => {
    const ended = vi.fn()
    setSessionEndedHandler(ended)
    vi.stubGlobal('fetch', respond(401, { reason: 'UNAUTHENTICATED' }))
    await expect(api('GET', '/organizations/org_1/credits')).rejects.toMatchObject({ status: 401 })
    expect(ended).toHaveBeenCalledTimes(1)
    await expect(api('POST', '/session', { establishesSession: true })).rejects.toBeInstanceOf(
      ApiError,
    )
    expect(ended).toHaveBeenCalledTimes(1)
  })

  it('does not treat a 403 as a lost session', async () => {
    const ended = vi.fn()
    setSessionEndedHandler(ended)
    vi.stubGlobal('fetch', respond(403, { reason: 'UNAUTHORIZED_SCOPE' }))
    await expect(post('/x', {})).rejects.toMatchObject({ status: 403 })
    expect(ended).not.toHaveBeenCalled()
  })

  it('says the API is unreachable on a network failure', async () => {
    vi.stubGlobal('fetch', vi.fn().mockRejectedValue(new TypeError('failed')))
    await expect(api('GET', '/x')).rejects.toMatchObject({ status: 0, reason: 'NETWORK' })
  })

  it('builds query strings without empty values', () => {
    expect(withQuery('/p', { a: 1, b: '', c: undefined, d: false })).toBe('/p?a=1&d=false')
    expect(withQuery('/p')).toBe('/p')
  })
})
