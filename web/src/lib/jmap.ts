import { ApiError, problemOf } from './api'

// A minimal JMAP client (RFC 8620, 8621) for the webmail proxy of concord-api
// (`/jmap/session`, `/jmap/api`). The proxy signs a client in with HTTP Basic:
// a mailbox address and one of its app passwords. The credentials live in
// memory for the lifetime of the page only, never in storage. Requests go to
// this origin's `/jmap/*`: the session's own `apiUrl` is ignored on purpose,
// so the credentials can never be sent to another host.

const using = [
  'urn:ietf:params:jmap:core',
  'urn:ietf:params:jmap:mail',
  'urn:ietf:params:jmap:submission',
]

export interface MailCredentials {
  address: string
  password: string
}

export interface JmapMailbox {
  id: string
  name: string
  role: string | null
  totalEmails: number
  unreadEmails: number
}

export interface EmailAddress {
  name?: string | null
  email: string
}

export interface MessageSummary {
  id: string
  subject: string | null
  from: EmailAddress[] | null
  receivedAt: string
  preview: string
  keywords: Record<string, boolean>
}

export interface Attachment {
  blobId: string
  name: string | null
  type: string
  size: number
}

export interface MessageBody extends MessageSummary {
  attachments?: Attachment[]
  to: EmailAddress[] | null
  cc: EmailAddress[] | null
  textBody: { partId: string; type: string }[]
  htmlBody: { partId: string; type: string }[]
  bodyValues: Record<string, { value: string; isTruncated: boolean }>
}

type MethodCall = [name: string, args: Record<string, unknown>, callId: string]
type MethodResponse = [name: string, args: Record<string, unknown>, callId: string]

export interface JmapSession {
  accountId: string
}

function authorization(credentials: MailCredentials): string {
  const bytes = new TextEncoder().encode(`${credentials.address}:${credentials.password}`)
  let binary = ''
  for (const byte of bytes) binary += String.fromCharCode(byte)
  return `Basic ${btoa(binary)}`
}

async function send(credentials: MailCredentials, path: string, body?: unknown): Promise<Response> {
  let response: Response
  try {
    response = await fetch(path, {
      method: body === undefined ? 'GET' : 'POST',
      headers: {
        Authorization: authorization(credentials),
        Accept: 'application/json',
        ...(body === undefined ? {} : { 'Content-Type': 'application/json' }),
      },
      body: body === undefined ? undefined : JSON.stringify(body),
      // The Basic credentials are explicit; the console cookie plays no part.
      credentials: 'omit',
      cache: 'no-store',
      referrerPolicy: 'no-referrer',
    })
  } catch {
    throw new ApiError(0, 'NETWORK', 'The mail server is not reachable.')
  }
  if (response.status === 401) {
    throw new ApiError(
      401,
      'MAILBOX_AUTH_FAILED',
      'The mailbox address or app password is not accepted.',
    )
  }
  if (!response.ok) throw await problemOf(response)
  return response
}

export async function openSession(credentials: MailCredentials): Promise<JmapSession> {
  const response = await send(credentials, '/jmap/session')
  const session = (await response.json()) as { primaryAccounts?: Record<string, string> }
  const accountId = session.primaryAccounts?.['urn:ietf:params:jmap:mail']
  if (!accountId) throw new ApiError(0, 'NO_MAIL_ACCOUNT', 'This mailbox has no mail account yet.')
  return { accountId }
}

async function call(credentials: MailCredentials, calls: MethodCall[]): Promise<MethodResponse[]> {
  const response = await send(credentials, '/jmap/api', { using, methodCalls: calls })
  const body = (await response.json()) as { methodResponses: MethodResponse[] }
  for (const [name, args] of body.methodResponses) {
    if (name === 'error') {
      const type = typeof args.type === 'string' ? args.type : 'serverFail'
      throw new ApiError(0, type, `The mail server refused the request (${type}).`)
    }
  }
  return body.methodResponses
}

// eslint-disable-next-line @typescript-eslint/no-unnecessary-type-parameters -- the caller names the expected shape
function result<T>(responses: MethodResponse[], callId: string): T {
  const found = responses.find((r) => r[2] === callId)
  if (!found) throw new ApiError(0, 'BAD_RESPONSE', 'The mail server sent an unexpected answer.')
  return found[1] as T
}

export async function listMailboxes(
  credentials: MailCredentials,
  accountId: string,
): Promise<JmapMailbox[]> {
  const responses = await call(credentials, [
    [
      'Mailbox/get',
      { accountId, properties: ['id', 'name', 'role', 'totalEmails', 'unreadEmails', 'sortOrder'] },
      'm',
    ],
  ])
  const { list } = result<{ list: (JmapMailbox & { sortOrder?: number })[] }>(responses, 'm')
  return [...list].sort(
    (a, b) => (a.sortOrder ?? 0) - (b.sortOrder ?? 0) || a.name.localeCompare(b.name),
  )
}

export const pageSize = 25

export async function listMessages(
  credentials: MailCredentials,
  accountId: string,
  mailboxId: string,
  position: number,
): Promise<{ messages: MessageSummary[]; total: number }> {
  const responses = await call(credentials, [
    [
      'Email/query',
      {
        accountId,
        filter: { inMailbox: mailboxId },
        sort: [{ property: 'receivedAt', isAscending: false }],
        position,
        limit: pageSize,
        calculateTotal: true,
      },
      'q',
    ],
    [
      'Email/get',
      {
        accountId,
        '#ids': { resultOf: 'q', name: 'Email/query', path: '/ids' },
        properties: ['id', 'subject', 'from', 'receivedAt', 'preview', 'keywords'],
      },
      'g',
    ],
  ])
  return {
    messages: result<{ list: MessageSummary[] }>(responses, 'g').list,
    total: result<{ total?: number }>(responses, 'q').total ?? 0,
  }
}

export async function readMessage(
  credentials: MailCredentials,
  accountId: string,
  id: string,
): Promise<MessageBody> {
  const responses = await call(credentials, [
    [
      'Email/get',
      {
        accountId,
        ids: [id],
        properties: [
          'id',
          'subject',
          'from',
          'to',
          'cc',
          'receivedAt',
          'preview',
          'keywords',
          'textBody',
          'htmlBody',
          'bodyValues',
          'attachments',
        ],
        fetchTextBodyValues: true,
        fetchHTMLBodyValues: true,
        maxBodyValueBytes: 262_144,
      },
      'g',
    ],
  ])
  const message = result<{ list: MessageBody[] }>(responses, 'g').list[0]
  if (!message) throw new ApiError(404, 'NOT_FOUND', 'The message no longer exists.')
  return message
}

/**
 * A blob of the mailbox. The proxy serves every download as an opaque
 * attachment, and the console only saves it, never renders it.
 */
export async function downloadAttachment(
  credentials: MailCredentials,
  accountId: string,
  blobId: string,
  name: string,
): Promise<Blob> {
  const path = [accountId, blobId, name].map(encodeURIComponent).join('/')
  const response = await send(credentials, `/jmap/download/${path}`)
  return response.blob()
}

export async function markRead(
  credentials: MailCredentials,
  accountId: string,
  id: string,
): Promise<void> {
  await call(credentials, [
    ['Email/set', { accountId, update: { [id]: { 'keywords/$seen': true } } }, 's'],
  ])
}

export interface Draft {
  to: string[]
  subject: string
  text: string
}

/** Saves a plain-text draft and submits it; Stalwart relays it through the core's send policy. */
export async function sendPlainText(
  credentials: MailCredentials,
  accountId: string,
  draft: Draft,
): Promise<void> {
  const setup = await call(credentials, [
    ['Mailbox/get', { accountId, properties: ['id', 'role'] }, 'm'],
    ['Identity/get', { accountId }, 'i'],
  ])
  const drafts = result<{ list: { id: string; role: string | null }[] }>(setup, 'm').list.find(
    (m) => m.role === 'drafts',
  )
  const identity =
    result<{ list: { id: string; email: string }[] }>(setup, 'i').list.find(
      (i) => i.email.toLowerCase() === credentials.address.toLowerCase(),
    ) ?? result<{ list: { id: string; email: string }[] }>(setup, 'i').list[0]
  if (!drafts || !identity)
    throw new ApiError(
      0,
      'NO_IDENTITY',
      'This mailbox cannot send yet: no Drafts folder or identity.',
    )
  const responses = await call(credentials, [
    [
      'Email/set',
      {
        accountId,
        create: {
          d: {
            mailboxIds: { [drafts.id]: true },
            keywords: { $draft: true, $seen: true },
            from: [{ email: identity.email }],
            to: draft.to.map((email) => ({ email })),
            subject: draft.subject,
            bodyStructure: { partId: 'body', type: 'text/plain' },
            bodyValues: { body: { value: draft.text } },
          },
        },
      },
      'e',
    ],
    [
      'EmailSubmission/set',
      {
        accountId,
        create: { s: { identityId: identity.id, emailId: '#d' } },
        onSuccessUpdateEmail: { '#s': { 'keywords/$draft': null } },
      },
      's',
    ],
  ])
  const emailSet = result<{ notCreated?: Record<string, { description?: string }> }>(responses, 'e')
  const submission = result<{ notCreated?: Record<string, { description?: string }> }>(
    responses,
    's',
  )
  const failure = emailSet.notCreated?.d ?? submission.notCreated?.s
  if (failure)
    throw new ApiError(
      422,
      'SEND_REFUSED',
      failure.description ?? 'The message was not accepted for sending.',
    )
}
