import { beforeEach, describe, expect, it, vi } from 'vitest'
import { ApiError, api, post, setActiveOrg, setCsrfToken, setSessionEndedHandler } from '@/lib/api'

function respond(status: number, body?: unknown): Response {
  return new Response(body === undefined ? null : JSON.stringify(body), {
    status,
    headers: { 'Content-Type': 'application/json' },
  })
}

function lastCall(fetchMock: ReturnType<typeof vi.fn>) {
  const [url, init] = fetchMock.mock.calls.at(-1) as [
    string,
    RequestInit & { headers: Record<string, string> },
  ]
  return { url, init }
}

describe('the API client', () => {
  beforeEach(() => {
    setCsrfToken('')
    setSessionEndedHandler(undefined)
  })

  it('sends same-origin, uncached, referrer-less requests with the cookie only', async () => {
    const fetchMock = vi.fn().mockResolvedValue(respond(200, { ok: true }))
    vi.stubGlobal('fetch', fetchMock)
    await api('GET', '/v1/domains', { query: { limit: 5, cursor: '', status: undefined } })
    const { url, init } = lastCall(fetchMock)
    expect(url).toBe('/v1/domains?limit=5')
    expect(init.credentials).toBe('same-origin')
    expect(init.cache).toBe('no-store')
    expect(init.referrerPolicy).toBe('no-referrer')
    expect(init.headers).not.toHaveProperty('Authorization')
  })

  it('adds the CSRF token to unsafe requests only', async () => {
    const fetchMock = vi.fn().mockImplementation(() => Promise.resolve(respond(200, {})))
    vi.stubGlobal('fetch', fetchMock)
    setCsrfToken('csrf_abc')
    await api('GET', '/console/v1/session')
    expect(lastCall(fetchMock).init.headers).not.toHaveProperty('X-CSRF-Token')
    for (const method of ['POST', 'PATCH', 'PUT', 'DELETE'] as const) {
      await api(method, '/console/v1/x', { body: {} })
      expect(lastCall(fetchMock).init.headers['X-CSRF-Token']).toBe('csrf_abc')
    }
  })

  it('adds a fresh idempotency key to creating posts, not to others', async () => {
    const fetchMock = vi.fn().mockImplementation(() => Promise.resolve(respond(201, {})))
    vi.stubGlobal('fetch', fetchMock)
    await post('/v1/domains', { name: 'a.example' })
    const first = lastCall(fetchMock).init.headers['Idempotency-Key']
    await post('/v1/domains', { name: 'a.example' })
    const second = lastCall(fetchMock).init.headers['Idempotency-Key']
    expect(first).toBeTruthy()
    expect(second).not.toBe(first)
    await api('POST', '/console/v1/login', { body: {} })
    expect(lastCall(fetchMock).init.headers).not.toHaveProperty('Idempotency-Key')
  })

  it('turns a problem document into an ApiError with its reason and request id', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(
        respond(422, {
          reason: 'SETTING_OUT_OF_RANGE',
          detail: 'Too high.',
          request_id: 'req_1',
        }),
      ),
    )
    const failure = await api('PATCH', '/v1/settings/x', { body: { value: 1 } }).catch(
      (e: unknown) => e,
    )
    expect(failure).toBeInstanceOf(ApiError)
    expect(failure).toMatchObject({
      status: 422,
      reason: 'SETTING_OUT_OF_RANGE',
      message: 'Too high.',
      requestId: 'req_1',
    })
  })

  it('survives an error body that is not JSON, and an unreachable API', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response('<html>', { status: 502 })))
    await expect(api('GET', '/v1/x')).rejects.toMatchObject({ status: 502, reason: 'UNKNOWN' })
    vi.stubGlobal('fetch', vi.fn().mockRejectedValue(new TypeError('failed')))
    await expect(api('GET', '/v1/x')).rejects.toMatchObject({ status: 0, reason: 'NETWORK' })
  })

  it('returns undefined for 204', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(null, { status: 204 })))
    await expect(api('DELETE', '/v1/x')).resolves.toBeUndefined()
  })

  it('signals a lost session on console and /v1 401s but not on login', async () => {
    const ended = vi.fn()
    setSessionEndedHandler(ended)
    vi.stubGlobal(
      'fetch',
      vi
        .fn()
        .mockImplementation(() => Promise.resolve(respond(401, { reason: 'UNAUTHENTICATED' }))),
    )
    await api('GET', '/console/v1/session').catch(() => undefined)
    expect(ended).toHaveBeenCalledTimes(1)
    await api('POST', '/console/v1/login', { body: {} }).catch(() => undefined)
    expect(ended).toHaveBeenCalledTimes(1)
    await api('GET', '/v1/domains').catch(() => undefined)
    expect(ended).toHaveBeenCalledTimes(2)
  })

  it('names the organization on /v1 calls only, and sends the CSRF token on unsafe ones', async () => {
    const fetchMock = vi.fn().mockImplementation(() => Promise.resolve(respond(200, {})))
    vi.stubGlobal('fetch', fetchMock)
    setCsrfToken('csrf-1')
    setActiveOrg('org_1')
    await api('GET', '/v1/domains')
    await api('POST', '/v1/domains', { body: { name: 'example.com' } })
    await api('GET', '/console/v1/session')
    const headersOf = (call: number) =>
      (fetchMock.mock.calls[call] as [string, RequestInit])[1].headers as Record<string, string>
    expect(headersOf(0)).toMatchObject({ 'X-Concord-Org': 'org_1' })
    expect(headersOf(0)).not.toHaveProperty('X-CSRF-Token')
    expect(headersOf(1)).toMatchObject({ 'X-Concord-Org': 'org_1', 'X-CSRF-Token': 'csrf-1' })
    expect(headersOf(2)).not.toHaveProperty('X-Concord-Org')
    const options = (fetchMock.mock.calls[1] as [string, RequestInit])[1]
    expect(options.credentials).toBe('same-origin')
    setActiveOrg('')
  })

  it('never touches web storage', async () => {
    const getItem = vi.spyOn(Storage.prototype, 'getItem')
    const setItem = vi.spyOn(Storage.prototype, 'setItem')
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(respond(200, {})))
    setCsrfToken('secret')
    await api('POST', '/console/v1/x', { body: {} })
    expect(getItem).not.toHaveBeenCalled()
    expect(setItem).not.toHaveBeenCalled()
  })
})
