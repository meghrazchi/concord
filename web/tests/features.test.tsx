import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { ContactImport, maxImportBytes } from '@/components/contacts/contact-import'
import { MailSearch } from '@/components/webmail/mail-search'
import { Attachments } from '@/components/webmail/attachments'
import { Credits } from '@/components/billing/credits'
import { Totp } from '@/components/security/totp'
import { CampaignForm } from '@/components/campaigns/campaign-form'
import { TemplateEditor } from '@/components/templates/template-editor'
import { setActiveOrg } from '@/lib/api'
import { saveFile } from '@/lib/download'
import { type ConsoleSession, SessionContext } from '@/lib/session'

vi.mock('@/lib/download', () => ({ saveFile: vi.fn() }))

const answer = (status: number, body?: unknown) =>
  new Response(body === undefined ? null : JSON.stringify(body), { status })
const refusal = (status: number, detail: string) =>
  answer(status, { reason: 'INVALID_ARGUMENT', detail })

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
        body: typeof init.body === 'string' ? JSON.parse(init.body) : init.body,
      })
      const respond = answers[`${method} ${path}`]
      return Promise.resolve(respond ? respond() : refusal(404, 'No such route.'))
    }),
  )
  return calls
}

const page = <T,>(data: T[]) => ({ data, next_cursor: null })

afterEach(() => {
  setActiveOrg('')
})

describe('contact import', () => {
  const choose = async (file: File) => {
    await userEvent.upload(screen.getByLabelText('CSV file'), file)
    await userEvent.click(screen.getByRole('button', { name: 'Import contacts' }))
  }

  it('refuses a file over the API limit without sending it', async () => {
    const calls = stubApi({})
    render(<ContactImport onImported={vi.fn()} />)

    await choose(new File(['x'.repeat(maxImportBytes + 1)], 'big.csv', { type: 'text/csv' }))

    expect(await screen.findByText(/larger than 8 MiB/)).toBeInTheDocument()
    expect(calls).toHaveLength(0)
  })

  it('sends the file as it is and reports a job that already finished', async () => {
    const onImported = vi.fn()
    const calls = stubApi({
      'POST /v1/contacts:import?provenance=unknown': () =>
        answer(202, {
          id: 'imp_1',
          status: 'failed',
          total_rows: 0,
          created: 0,
          updated: 0,
          duplicates: 0,
          invalid: 0,
          suppressed: 0,
          errors: [],
          failure_code: 'BAD_HEADER',
        }),
    })
    render(<ContactImport onImported={onImported} />)
    const file = new File(['email\n'], 'people.csv', { type: 'text/csv' })

    await choose(file)

    expect(await screen.findByText('Failure: BAD_HEADER')).toBeInTheDocument()
    expect(calls[0]?.body).toBe(file)
    expect(onImported).toHaveBeenCalled()
    expect(screen.queryByRole('button', { name: 'Check progress' })).toBeNull()
  })
})

describe('mail search', () => {
  const search = async (text: string) => {
    await userEvent.type(screen.getByLabelText('Search words'), text)
    await userEvent.click(screen.getByRole('button', { name: 'Search' }))
  }

  it('asks to sign in to the console without a session', async () => {
    stubApi({ 'GET /console/v1/session': () => refusal(401, 'Sign in.') })
    render(<MailSearch />)

    await search('invoice')

    expect(await screen.findByText(/Sign in to the console first/)).toBeInTheDocument()
  })

  it('searches the chosen organization and follows the cursor', async () => {
    const hit = (id: string) => ({
      mailbox_id: 'mbx_1',
      message_id: id,
      folder: null,
      from_name: null,
      from_address: null,
      subject: `Subject ${id}`,
      received_at: null,
      unread: false,
      has_attachment: false,
    })
    const calls = stubApi({
      'GET /console/v1/session': () =>
        answer(200, { memberships: [{ org_id: 'org_1' }, { org_id: 'org_2' }] }),
      'GET /v1/mail/search?q=a&limit=25': () =>
        answer(200, { data: [hit('1')], next_cursor: 'c2', estimated_total: 2 }),
      'GET /v1/mail/search?q=a&limit=25&cursor=c2': () =>
        answer(200, { data: [hit('2')], next_cursor: null, estimated_total: 2 }),
    })
    render(<MailSearch />)

    await search('a')
    await userEvent.click(await screen.findByRole('button', { name: 'More results' }))

    expect(await screen.findByRole('cell', { name: 'Subject 2' })).toBeInTheDocument()
    expect(screen.getByRole('cell', { name: 'Subject 1' })).toBeInTheDocument()
    expect(screen.getByLabelText('Organization to search')).toHaveValue('org_1')
    expect(calls).toHaveLength(3)
  })
})

describe('attachments', () => {
  const credentials = { address: 'a@example.test', password: 'p' }

  it('saves the downloaded blob under the attachment name, encoding the path', async () => {
    const calls = stubApi({
      'GET /jmap/download/acc/blob/a%2Fb.txt': () => new Response('data'),
    })
    render(
      <Attachments
        credentials={credentials}
        accountId="acc"
        attachments={[{ blobId: 'blob', name: 'a/b.txt', type: 'text/plain', size: 4 }]}
      />,
    )

    await userEvent.click(screen.getByRole('button', { name: /Download/ }))

    await waitFor(() => {
      expect(saveFile).toHaveBeenCalledWith('a/b.txt', expect.anything())
    })
    expect(calls).toHaveLength(1)
  })

  it('shows nothing for a message without attachments', () => {
    const { container } = render(
      <Attachments credentials={credentials} accountId="acc" attachments={[]} />,
    )

    expect(container).toBeEmptyDOMElement()
  })
})

describe('credits', () => {
  const answers = (url: string) => ({
    'GET /v1/credits': () =>
      answer(200, {
        balance: 100,
        currency: 'usd',
        next_expiry_at: null,
        next_expiry_amount: 0,
      }),
    'GET /v1/credits/ledger?limit=50': () => answer(200, page([])),
    'POST /v1/billing/credits/checkout': () => answer(200, { url }),
  })

  it('offers no purchase to someone who may not pay', async () => {
    stubApi(answers(''))
    render(<Credits canPurchase={false} />)

    expect(await screen.findByText('No credit entries yet.')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Buy credits on Stripe' })).toBeNull()
  })

  it('never follows a checkout address that is not Stripe', async () => {
    const calls = stubApi(answers('https://stripe.evil.example/pay'))
    render(<Credits canPurchase />)

    await userEvent.type(await screen.findByLabelText('Amount to buy (USD)'), '5')
    await userEvent.click(screen.getByRole('button', { name: 'Buy credits on Stripe' }))

    expect(await screen.findByRole('alert')).toBeInTheDocument()
    expect(calls.at(-1)?.body).toEqual({ amount: 500 })
  })
})

describe('authenticator app', () => {
  const renderTotp = (enabled: boolean) => {
    const refresh = vi.fn()
    const session = { session: { user: { totp_enabled: enabled } }, refresh }
    render(
      <SessionContext.Provider value={session as unknown as ConsoleSession}>
        <Totp />
      </SessionContext.Provider>,
    )
    return refresh
  }

  it.each([
    ['123456', { password: 'pw', code: '123456' }],
    ['abcd-efgh', { password: 'pw', recovery_code: 'abcd-efgh' }],
  ])('turns off with %s', async (entered, body) => {
    const calls = stubApi({
      'POST /console/v1/totp/disable': () => answer(200, { csrf_token: 'next' }),
    })
    const refresh = renderTotp(true)

    await userEvent.type(screen.getByLabelText('Password to turn the authenticator app off'), 'pw')
    await userEvent.type(screen.getByLabelText('Code or recovery code'), entered)
    await userEvent.click(screen.getByRole('button', { name: 'Turn off' }))

    await waitFor(() => {
      expect(refresh).toHaveBeenCalled()
    })
    expect(calls[0]?.body).toEqual(body)
  })

  it('shows why setting it up failed and stays off', async () => {
    stubApi({ 'POST /console/v1/totp/enroll': () => refusal(400, 'Wrong password.') })
    renderTotp(false)

    await userEvent.type(screen.getByLabelText('Password to set up the authenticator app'), 'x')
    await userEvent.click(screen.getByRole('button', { name: 'Set up authenticator app' }))

    expect(await screen.findByText(/Wrong password/)).toBeInTheDocument()
  })
})

describe('campaign form', () => {
  it('offers only verified domains and published marketing templates', async () => {
    stubApi({
      'GET /v1/domains?limit=100': () =>
        answer(
          200,
          page([
            { id: 'd1', name: 'ok.example', status: 'active' },
            { id: 'd2', name: 'no.example', status: 'pending' },
          ]),
        ),
      'GET /v1/audiences?limit=100': () => answer(200, page([])),
      'GET /v1/templates?limit=100': () =>
        answer(
          200,
          page([
            { id: 't1', slug: 'a', name: 'Sale', stream: 'marketing', active_version: 1 },
            { id: 't2', slug: 'b', name: 'Draft', stream: 'marketing', active_version: 0 },
            { id: 't3', slug: 'c', name: 'Receipt', stream: 'transactional', active_version: 1 },
          ]),
        ),
    })
    render(<CampaignForm onSaved={vi.fn()} onClose={vi.fn()} />)

    expect(await screen.findByRole('option', { name: 'ok.example' })).toBeInTheDocument()
    expect(screen.getByRole('option', { name: 'Sale' })).toBeInTheDocument()
    for (const name of ['no.example', 'Draft', 'Receipt']) {
      expect(screen.queryByRole('option', { name })).toBeNull()
    }
  })
})

describe('template editor', () => {
  it('keeps hand-written MJML in source mode', async () => {
    stubApi({})
    render(
      <TemplateEditor
        detail={{
          template: {
            id: 't',
            slug: 's',
            name: 'N',
            stream: 'transactional',
            active_version: 1,
          },
          version: {
            id: 'v',
            number: 1,
            subject: 'S',
            mjml: '<mjml></mjml>',
            required_variables: [],
            created_at: null,
          },
        }}
        onSaved={vi.fn()}
        onClose={vi.fn()}
      />,
    )

    await userEvent.selectOptions(screen.getByLabelText('Editor'), 'blocks')

    expect(screen.getByText(/cannot open this source/)).toBeInTheDocument()
    expect(screen.getByLabelText('MJML source')).toHaveValue('<mjml></mjml>')
  })

  it('refuses sample variables that are not an object before calling the API', async () => {
    const calls = stubApi({})
    render(<TemplateEditor onSaved={vi.fn()} onClose={vi.fn()} />)

    await userEvent.type(screen.getByLabelText('Sample variables (JSON)'), '1')
    await userEvent.click(screen.getByRole('button', { name: 'Validate and preview' }))

    expect(await screen.findByRole('alert')).toBeInTheDocument()
    expect(calls).toHaveLength(0)
  })
})
