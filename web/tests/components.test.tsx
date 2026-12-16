import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import { MessageFrame } from '@/components/message-frame'
import { SettingsPanel } from '@/components/settings-panel'
import { DataTable, ErrorNote, SecretOnce } from '@/components/ui'
import { ApiError } from '@/lib/api'

const json = (status: number, body: unknown) => new Response(JSON.stringify(body), { status })

describe('ErrorNote', () => {
  it('explains the session gap on /v1 without alarming the member', () => {
    render(<ErrorNote error={new ApiError(401, 'UNAUTHENTICATED', 'Use an API key.')} />)
    expect(screen.getByText(/does not accept console sessions here yet/)).toBeInTheDocument()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('shows other failures as alerts with the request id', () => {
    render(<ErrorNote error={new ApiError(500, 'INTERNAL', 'Boom.', 'req_9')} />)
    expect(screen.getByRole('alert')).toHaveTextContent('Boom.')
    expect(screen.getByRole('alert')).toHaveTextContent('req_9')
  })

  it('renders nothing without an error', () => {
    const { container } = render(<ErrorNote error={undefined} />)
    expect(container).toBeEmptyDOMElement()
  })
})

describe('DataTable', () => {
  it('has a caption and column headers for screen readers, and an empty state', () => {
    const columns = [{ header: 'Name', cell: (r: { n: string }) => r.n }]
    const { rerender } = render(
      <DataTable caption="People" columns={columns} rows={[{ n: 'Ana' }]} rowKey={(r) => r.n} />,
    )
    expect(screen.getByRole('table', { name: 'People' })).toBeInTheDocument()
    expect(screen.getByRole('columnheader', { name: 'Name' })).toBeInTheDocument()
    rerender(
      <DataTable
        caption="People"
        columns={columns}
        rows={[]}
        rowKey={(r) => r.n}
        empty="Nobody."
      />,
    )
    expect(screen.getByText('Nobody.')).toBeInTheDocument()
  })
})

describe('SecretOnce', () => {
  it('shows the secret until it is acknowledged', async () => {
    const done = vi.fn()
    render(<SecretOnce label="Secret" secret="whsec_123" onDone={done} />)
    expect(screen.getByText('whsec_123')).toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'I have saved it' }))
    expect(done).toHaveBeenCalled()
  })
})

describe('MessageFrame', () => {
  it('embeds mail only in an opaque-origin sandboxed iframe and never in this DOM', () => {
    const html = '<p id="injected">Hello</p><script>window.hacked = true</script>'
    render(<MessageFrame html={html} title="Message content" />)
    const frame = screen.getByTitle('Message content')
    expect(frame.tagName).toBe('IFRAME')
    expect(frame).toHaveAttribute(
      'sandbox',
      'allow-scripts allow-popups allow-popups-to-escape-sandbox',
    )
    expect(frame.getAttribute('sandbox')).not.toContain('allow-same-origin')
    expect(frame).toHaveAttribute('src', '/message-viewer.html')
    expect(frame).not.toHaveAttribute('srcdoc')
    expect(document.getElementById('injected')).toBeNull()
  })
})

const catalog = [
  {
    key: 'sending.daily_quota',
    category: 'sending',
    description: 'Recipients per day.',
    type: 'int',
    value: 1000,
    source: 'plan',
    plan: 'growth',
    range: { min: 1, max: 5000 },
    editable: true,
    sensitive: false,
  },
  {
    key: 'sending.mcp_hourly_budget',
    category: 'sending',
    description: 'Agent sends.',
    type: 'int',
    value: 20,
    source: 'override',
    plan: 'growth',
    range: { max: 100 },
    editable: false,
    sensitive: false,
  },
  {
    key: 'security.hidden',
    category: 'security',
    description: 'Secret thing.',
    type: 'string',
    value: 'x',
    source: 'default',
    plan: null,
    editable: true,
    sensitive: true,
  },
  {
    key: 'retention.max_body_days',
    category: 'retention',
    description: 'Days.',
    type: 'int',
    value: 30,
    source: 'default',
    plan: null,
    editable: true,
    sensitive: false,
  },
]

describe('SettingsPanel (rendered from the catalog)', () => {
  it('lists the settings of its area with source and range, and locks staff overrides', async () => {
    vi.stubGlobal(
      'fetch',
      vi
        .fn()
        .mockImplementation(() => Promise.resolve(json(200, { data: catalog, next_cursor: null }))),
    )
    render(<SettingsPanel categoryPrefix="sending." title="Sending" canWrite />)
    expect(await screen.findByText('sending.daily_quota')).toBeInTheDocument()
    expect(screen.getByText(/From the growth plan/)).toBeInTheDocument()
    expect(screen.getByText(/1 to 5000/)).toBeInTheDocument()
    expect(screen.getByText(/Set by Concord staff \(read-only\)/)).toBeInTheDocument()
    expect(screen.getByLabelText('New value for sending.daily_quota')).toBeInTheDocument()
    expect(
      screen.queryByLabelText('New value for sending.mcp_hourly_budget'),
    ).not.toBeInTheDocument()
    expect(screen.queryByText('retention.max_body_days')).not.toBeInTheDocument()
  })

  it('shows no edit controls to a member who cannot write, and never edits sensitive values', async () => {
    vi.stubGlobal(
      'fetch',
      vi
        .fn()
        .mockImplementation(() => Promise.resolve(json(200, { data: catalog, next_cursor: null }))),
    )
    const { unmount } = render(
      <SettingsPanel categoryPrefix="sending." title="Sending" canWrite={false} />,
    )
    await screen.findByText('sending.daily_quota')
    expect(screen.queryByRole('button', { name: 'Save' })).not.toBeInTheDocument()
    unmount()
    render(<SettingsPanel categoryPrefix="security." title="Security" canWrite />)
    await screen.findByText('security.hidden')
    expect(screen.getByText('hidden')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Save' })).not.toBeInTheDocument()
  })

  it('sends a typed value and shows the range error of the plan', async () => {
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(json(200, { data: catalog, next_cursor: null }))
      .mockResolvedValueOnce(json(422, { reason: 'SETTING_OUT_OF_RANGE', detail: 'At most 5000.' }))
    vi.stubGlobal('fetch', fetchMock)
    render(<SettingsPanel categoryPrefix="sending." title="Sending" canWrite />)
    const input = await screen.findByLabelText('New value for sending.daily_quota')
    await userEvent.clear(input)
    await userEvent.type(input, '99999')
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => {
      expect(screen.getByRole('alert')).toHaveTextContent('At most 5000.')
    })
    const [url, init] = fetchMock.mock.calls[1] as [string, RequestInit]
    expect(url).toBe('/v1/settings/sending.daily_quota')
    expect(init.method).toBe('PATCH')
    expect(JSON.parse(init.body as string)).toEqual({ value: 99999 })
  })
})
