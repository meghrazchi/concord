// The one place that talks to the staff API (docs/API.md §6i). Same origin
// only: the session is an HttpOnly cookie the browser attaches by itself, and
// every unsafe request carries the CSRF token the session endpoint issued in
// `X-Concord-CSRF`. The token lives in memory. Nothing is written to
// localStorage or sessionStorage (an ESLint rule forbids both).

export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly reason: string,
    message: string,
    readonly requestId?: string,
    readonly field?: string,
  ) {
    super(message)
    this.name = 'ApiError'
  }
}

export type Query = Record<string, string | number | boolean | undefined>

export const apiPrefix = '/admin/v1'
export const csrfHeader = 'X-Concord-CSRF'

let csrfToken = ''
let onSessionEnded: (() => void) | undefined

/** Remembers the CSRF token of the session response (memory only). */
export function setCsrfToken(token: string): void {
  csrfToken = token
}

/** Called when the API answers 401 to a call of an established session. */
export function setSessionEndedHandler(handler: (() => void) | undefined): void {
  onSessionEnded = handler
}

export function withQuery(path: string, query?: Query): string {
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
  let detail = `The staff API answered ${String(response.status)}.`
  let requestId: string | undefined
  let field: string | undefined
  try {
    const problem = (await response.json()) as Record<string, unknown>
    if (typeof problem.reason === 'string') reason = problem.reason
    if (typeof problem.detail === 'string' && problem.detail) detail = problem.detail
    else if (typeof problem.title === 'string') detail = problem.title
    if (typeof problem.request_id === 'string') requestId = problem.request_id
    if (typeof problem.field === 'string') field = problem.field
  } catch {
    // A body that is not a problem document: keep the status text.
  }
  return new ApiError(response.status, reason, detail, requestId, field)
}

export interface RequestOptions {
  body?: unknown
  query?: Query
  signal?: AbortSignal
  /** The call that creates the session: a 401 is an answer, not a lost session. */
  establishesSession?: boolean
}

export async function api<T = undefined>(
  method: 'GET' | 'POST' | 'PUT' | 'DELETE',
  path: string,
  options: RequestOptions = {},
): Promise<T> {
  const headers: Record<string, string> = { Accept: 'application/json' }
  if (options.body !== undefined) headers['Content-Type'] = 'application/json'
  if (method !== 'GET' && csrfToken) headers[csrfHeader] = csrfToken
  let response: Response
  try {
    response = await fetch(withQuery(`${apiPrefix}${path}`, options.query), {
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
    throw new ApiError(0, 'NETWORK', 'The staff API is not reachable.')
  }
  if (!response.ok) {
    const failure = await problemOf(response)
    if (response.status === 401 && !options.establishesSession) onSessionEnded?.()
    throw failure
  }
  if (response.status === 204) return undefined as T
  return (await response.json()) as T
}

export const get = <T>(path: string, query?: Query, signal?: AbortSignal) =>
  api<T>('GET', path, { query, signal })
export const post = <T = undefined>(path: string, body?: unknown) => api<T>('POST', path, { body })
export const put = <T = undefined>(path: string, body?: unknown) => api<T>('PUT', path, { body })
