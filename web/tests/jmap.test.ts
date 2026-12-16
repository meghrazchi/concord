import { describe, expect, it, vi } from 'vitest'
import { listMessages, openSession, sendPlainText } from '@/lib/jmap'

const credentials = { address: 'ana@example.com', password: 'p@ss:word' }
const json = (body: unknown) =>
  new Response(JSON.stringify(body), {
    status: 200,
    headers: { 'Content-Type': 'application/json' },
  })

function callOf(fetchMock: ReturnType<typeof vi.fn>, index = -1) {
  const [url, init] = fetchMock.mock.calls.at(index) as [
    string,
    RequestInit & { headers: Record<string, string> },
  ]
  return {
    url,
    init,
    body: init.body
      ? (JSON.parse(init.body as string) as {
          methodCalls: [string, Record<string, unknown>, string][]
        })
      : undefined,
  }
}

describe('the JMAP client', () => {
  it('signs in with HTTP Basic against this origin only, without the console cookie', async () => {
    const fetchMock = vi.fn().mockResolvedValue(
      json({
        primaryAccounts: { 'urn:ietf:params:jmap:mail': 'acc_1' },
        apiUrl: 'https://elsewhere.example/jmap/api',
      }),
    )
    vi.stubGlobal('fetch', fetchMock)
    const session = await openSession(credentials)
    expect(session.accountId).toBe('acc_1')
    const { url, init } = callOf(fetchMock)
    expect(url).toBe('/jmap/session')
    expect(init.credentials).toBe('omit')
    expect(init.headers.Authorization).toBe(`Basic ${btoa('ana@example.com:p@ss:word')}`)
  })

  it('encodes non-ASCII passwords as UTF-8', async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValue(json({ primaryAccounts: { 'urn:ietf:params:jmap:mail': 'a' } }))
    vi.stubGlobal('fetch', fetchMock)
    await openSession({ address: 'a@example.com', password: 'pässwörd' })
    const header = callOf(fetchMock).init.headers.Authorization ?? ''
    expect(
      new TextDecoder().decode(Uint8Array.from(atob(header.slice(6)), (c) => c.charCodeAt(0))),
    ).toBe('a@example.com:pässwörd')
  })

  it('reports a mailbox without a mail account and a refused sign-in', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(json({ primaryAccounts: {} })))
    await expect(openSession(credentials)).rejects.toMatchObject({ reason: 'NO_MAIL_ACCOUNT' })
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(
        new Response(JSON.stringify({ reason: 'UNAUTHENTICATED', detail: 'No.' }), {
          status: 401,
        }),
      ),
    )
    await expect(openSession(credentials)).rejects.toMatchObject({
      status: 401,
      reason: 'MAILBOX_AUTH_FAILED',
    })
  })

  it('pages messages newest first with a back-reference to the query', async () => {
    const fetchMock = vi.fn().mockResolvedValue(
      json({
        methodResponses: [
          ['Email/query', { ids: ['1'], total: 40 }, 'q'],
          ['Email/get', { list: [{ id: '1' }] }, 'g'],
        ],
      }),
    )
    vi.stubGlobal('fetch', fetchMock)
    const page = await listMessages(credentials, 'acc_1', 'mbx_1', 25)
    expect(page).toEqual({ messages: [{ id: '1' }], total: 40 })
    const query = callOf(fetchMock).body?.methodCalls[0]?.[1]
    expect(query).toMatchObject({
      position: 25,
      limit: 25,
      filter: { inMailbox: 'mbx_1' },
      sort: [{ property: 'receivedAt', isAscending: false }],
    })
  })

  it('turns a JMAP method error into a failure', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(json({ methodResponses: [['error', { type: 'forbidden' }, 'q']] })),
    )
    await expect(listMessages(credentials, 'acc_1', 'mbx_1', 0)).rejects.toMatchObject({
      reason: 'forbidden',
    })
  })

  it('sends plain text as a draft plus a submission for the matching identity', async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        json({
          methodResponses: [
            ['Mailbox/get', { list: [{ id: 'd', role: 'drafts' }] }, 'm'],
            [
              'Identity/get',
              {
                list: [
                  { id: 'i1', email: 'other@example.com' },
                  { id: 'i2', email: 'ANA@example.com' },
                ],
              },
              'i',
            ],
          ],
        }),
      )
      .mockResolvedValueOnce(
        json({
          methodResponses: [
            ['Email/set', { created: { d: { id: 'e' } } }, 'e'],
            ['EmailSubmission/set', { created: { s: { id: 's' } } }, 's'],
          ],
        }),
      )
    vi.stubGlobal('fetch', fetchMock)
    await sendPlainText(credentials, 'acc_1', {
      to: ['bob@example.org'],
      subject: 'Hi',
      text: 'Body',
    })
    const [create, submit] = callOf(fetchMock).body?.methodCalls ?? []
    expect(create?.[1]).toMatchObject({
      create: {
        d: {
          mailboxIds: { d: true },
          to: [{ email: 'bob@example.org' }],
          bodyValues: { body: { value: 'Body' } },
        },
      },
    })
    expect(submit?.[1]).toMatchObject({ create: { s: { identityId: 'i2', emailId: '#d' } } })
  })

  it('reports a message the server did not accept', async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(
        json({
          methodResponses: [
            ['Mailbox/get', { list: [{ id: 'd', role: 'drafts' }] }, 'm'],
            ['Identity/get', { list: [{ id: 'i', email: 'ana@example.com' }] }, 'i'],
          ],
        }),
      )
      .mockResolvedValueOnce(
        json({
          methodResponses: [
            ['Email/set', { notCreated: { d: { description: 'Too big' } } }, 'e'],
            ['EmailSubmission/set', {}, 's'],
          ],
        }),
      )
    vi.stubGlobal('fetch', fetchMock)
    await expect(
      sendPlainText(credentials, 'acc_1', { to: ['b@example.org'], subject: 's', text: 't' }),
    ).rejects.toMatchObject({ reason: 'SEND_REFUSED', message: 'Too big' })
  })

  it('refuses to send without a Drafts folder', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn().mockResolvedValue(
        json({
          methodResponses: [
            ['Mailbox/get', { list: [] }, 'm'],
            ['Identity/get', { list: [] }, 'i'],
          ],
        }),
      ),
    )
    await expect(
      sendPlainText(credentials, 'acc_1', { to: ['b@example.org'], subject: 's', text: 't' }),
    ).rejects.toMatchObject({ reason: 'NO_IDENTITY' })
  })
})
