import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { AuditLog } from '@/components/audit-log'
import { DeleteOrganization, EraseAccount } from '@/components/danger-zone'
import { DataExport } from '@/components/data-export'

const answer = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status })

/** Stubs fetch with one answer for every call and records the calls. */
function stubApi(respond: (path: string, method: string) => Response) {
  const calls: string[] = []
  vi.stubGlobal(
    'fetch',
    vi.fn((path: string, init: RequestInit = {}) => {
      const method = init.method ?? 'GET'
      calls.push(`${method} ${path}`)
      return Promise.resolve(respond(path, method))
    }),
  )
  return calls
}

const exportRow = (status: string) => ({
  id: 'pex_1',
  subject: 'organization',
  status,
  size_bytes: 2048,
  failure_code: null,
  created_at: '2026-12-01T10:00:00Z',
  expires_at: '2026-12-02T10:00:00Z',
})

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('the audit log', () => {
  it('lists events and sends the chosen filters', async () => {
    const calls = stubApi(() =>
      answer({
        data: [
          {
            id: 'aud_1',
            actor_type: 'staff',
            actor_id: 'staff_1',
            action: 'org.suspend',
            result_reason: 'OK',
            occurred_at: '2026-12-01T10:00:00Z',
          },
        ],
        next_cursor: null,
      }),
    )
    render(<AuditLog />)
    expect(await screen.findByText('org.suspend')).toBeInTheDocument()

    await userEvent.type(screen.getByLabelText('Action'), 'org.')
    await userEvent.type(screen.getByLabelText('To (UTC)'), '2026-12-01')
    await userEvent.click(screen.getByRole('button', { name: 'Filter' }))
    await waitFor(() => {
      expect(calls.at(-1)).toContain('action=org.')
    })
    expect(calls.at(-1)).toContain('to=2026-12-02T00%3A00%3A00.000Z')
  })
})

describe('data exports', () => {
  it('requests an export and offers no second one while it is pending', async () => {
    let pending = false
    const calls = stubApi((_path, method) => {
      if (method === 'POST') {
        pending = true
        return answer(exportRow('pending'), 202)
      }
      return answer({ data: pending ? [exportRow('pending')] : [], next_cursor: null })
    })
    render(<DataExport subject="organization" />)
    await userEvent.click(await screen.findByRole('button', { name: 'Request export' }))
    expect(await screen.findByText('pending')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Request export' })).toBeDisabled()
    expect(calls).toContain('POST /v1/privacy/exports')
  })

  it('downloads a completed export with the session', async () => {
    const calls = stubApi((path) =>
      path.endsWith('/download')
        ? new Response('zip')
        : answer({ data: [exportRow('completed')], next_cursor: null }),
    )
    URL.createObjectURL = vi.fn(() => 'blob:export')
    URL.revokeObjectURL = vi.fn()
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => undefined)
    render(<DataExport subject="organization" />)
    await userEvent.click(await screen.findByRole('button', { name: /Download/ }))
    await waitFor(() => {
      expect(click).toHaveBeenCalled()
    })
    expect(calls).toContain('GET /v1/privacy/exports/pex_1/download')
    click.mockRestore()
  })
})

describe('the danger zone', () => {
  it('deletes the organization only after its slug is typed', async () => {
    const calls = stubApi(() => new Response(null, { status: 204 }))
    const onDeleted = vi.fn()
    const org = {
      id: 'org_1',
      slug: 'acme',
      name: 'Acme',
      tx_body_purge_days: 30,
      suspended: false,
    }
    render(<DeleteOrganization org={org} onDeleted={onDeleted} />)
    const button = screen.getByRole('button', { name: 'Delete organization' })
    expect(button).toBeDisabled()
    await userEvent.type(screen.getByLabelText('Type acme to confirm'), 'acme')
    await userEvent.click(button)
    await waitFor(() => {
      expect(onDeleted).toHaveBeenCalled()
    })
    expect(calls).toEqual(['DELETE /console/v1/orgs/org_1?confirm=acme'])
  })

  it('shows why an account was not erased', async () => {
    stubApi(() => answer({ reason: 'CONFLICT', detail: 'You are the only owner.' }, 409))
    const onErased = vi.fn()
    render(<EraseAccount onErased={onErased} />)
    await userEvent.type(screen.getByLabelText('Your email address'), 'ana@example.com')
    await userEvent.type(screen.getByLabelText('Your password'), 'secret')
    await userEvent.click(screen.getByRole('button', { name: 'Erase my account' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('You are the only owner.')
    expect(onErased).not.toHaveBeenCalled()
  })
})
