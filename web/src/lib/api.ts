// The one place that talks to the Go API. Same origin only: the session is an
// HttpOnly `__Host-` cookie the browser attaches by itself, and unsafe
// requests carry the CSRF token the API issued (docs/API.md §9). The same
// session calls the organization API (`/v1`, docs/API.md "The console
// session"), which also needs the organization the member is working in. No
// token is ever written to localStorage or sessionStorage (an ESLint rule
// forbids both).

export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly reason: string,
    message: string,
    readonly requestId?: string,
    readonly details?: Record<string, unknown>,
  ) {
    super(message)
    this.name = 'ApiError'
  }
}

export type Query = Record<string, string | number | boolean | undefined>

export interface RequestOptions {
  body?: unknown
  query?: Query
  /** Adds a fresh Idempotency-Key (required on POSTs that create or send). */
  idempotent?: boolean
  signal?: AbortSignal
}

export interface Page<T> {
  data: T[]
  next_cursor: string | null
}

const csrfHeader = 'X-CSRF-Token'
const orgHeader = 'X-Concord-Org'
let csrfToken = ''
let activeOrg = ''
let onSessionEnded: (() => void) | undefined

/** Remembers the CSRF token from the session or sign-in response (memory only). */
export function setCsrfToken(token: string): void {
  csrfToken = token
}

/** Remembers the organization `/v1` calls are for (the member's choice, memory only). */
export function setActiveOrg(orgId: string): void {
  activeOrg = orgId
}

/** The organization chosen last (memory only), so a page can open the console in it. */
export function getActiveOrg(): string {
  return activeOrg
}

/** Called when a console or `/v1` endpoint answers 401: the session is gone. */
export function setSessionEndedHandler(handler: (() => void) | undefined): void {
  onSessionEnded = handler
}

function withQuery(path: string, query?: Query): string {
  if (!query) return path
  const params = new URLSearchParams()
  for (const [key, value] of Object.entries(query)) {
    if (value !== undefined && value !== '') params.set(key, String(value))
  }
  const text = params.toString()
  return text ? `${path}?${text}` : path
}

export async function problemOf(response: Response): Promise<ApiError> {
  let reason = 'UNKNOWN'
  let detail = `The API answered ${String(response.status)}.`
  let requestId: string | undefined
  let details: Record<string, unknown> | undefined
  try {
    const problem = (await response.json()) as Record<string, unknown>
    if (typeof problem.reason === 'string') reason = problem.reason
    if (typeof problem.detail === 'string' && problem.detail) detail = problem.detail
    else if (typeof problem.title === 'string') detail = problem.title
    if (typeof problem.request_id === 'string') requestId = problem.request_id
    details = problem
  } catch {
    // A body that is not a problem document: keep the status text.
  }
  return new ApiError(response.status, reason, detail, requestId, details)
}

export async function api<T = undefined>(
  method: 'GET' | 'POST' | 'PATCH' | 'PUT' | 'DELETE',
  path: string,
  options: RequestOptions = {},
): Promise<T> {
  const headers: Record<string, string> = { Accept: 'application/json' }
  if (options.body !== undefined) headers['Content-Type'] = 'application/json'
  if (method !== 'GET' && csrfToken) headers[csrfHeader] = csrfToken
  if (path.startsWith('/v1/') && activeOrg) headers[orgHeader] = activeOrg
  if (options.idempotent) headers['Idempotency-Key'] = crypto.randomUUID()
  let response: Response
  try {
    response = await fetch(withQuery(path, options.query), {
      method,
      headers,
      body: options.body === undefined ? undefined : JSON.stringify(options.body),
      credentials: 'same-origin',
      cache: 'no-store',
      referrerPolicy: 'no-referrer',
      signal: options.signal,
    })
  } catch (error) {
    if (error instanceof DOMException && error.name === 'AbortError') throw error
    throw new ApiError(0, 'NETWORK', 'The API is not reachable.')
  }
  if (!response.ok) {
    const failure = await problemOf(response)
    const isApiCall = path.startsWith('/console/v1/') || path.startsWith('/v1/')
    if (response.status === 401 && isApiCall && !path.includes('/login')) {
      onSessionEnded?.()
    }
    throw failure
  }
  if (response.status === 204) return undefined as T
  return (await response.json()) as T
}

/** Fetches a file with the same session and organization headers as `api`. */
export async function download(path: string): Promise<Blob> {
  const headers: Record<string, string> = activeOrg ? { [orgHeader]: activeOrg } : {}
  const response = await fetch(path, {
    headers,
    credentials: 'same-origin',
    cache: 'no-store',
    referrerPolicy: 'no-referrer',
  })
  if (!response.ok) throw await problemOf(response)
  return response.blob()
}

export const get = <T>(path: string, query?: Query, signal?: AbortSignal) =>
  api<T>('GET', path, { query, signal })
export const post = <T = undefined>(path: string, body?: unknown, idempotent = true) =>
  api<T>('POST', path, { body, idempotent })
export const patch = <T>(path: string, body: unknown) => api<T>('PATCH', path, { body })
export const del = (path: string) => api('DELETE', path)
