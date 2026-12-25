import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import AuditPage from '@/app/(console)/audit/page'

/** Answers every call with the page its token asks for and records the queries. */
function stubAudit(respond: (query: URLSearchParams) => Response) {
  const queries: URLSearchParams[] = []
  vi.stubGlobal(
    'fetch',
    vi.fn((path: string) => {
      const query = new URL(path, 'http://staff.invalid').searchParams
      queries.push(query)
      return Promise.resolve(respond(query))
    }),
  )
  return queries
}

const onePage = (action: string, next = '') =>
  new Response(
    JSON.stringify({
      events: [{ id: `aud_${action}`, organization_id: 'org_1', actor_type: 'staff', action }],
      page: { next_page_token: next },
    }),
  )

afterEach(() => {
  vi.unstubAllGlobals()
})

describe('the Audit page', () => {
  it('asks for staff actions first and pages with the token', async () => {
    const queries = stubAudit((query) =>
      query.get('page_token') ? onePage('org.resume') : onePage('org.suspend', 'next-1'),
    )
    render(<AuditPage />)

    expect(await screen.findByRole('cell', { name: 'org.suspend' })).toBeInTheDocument()
    expect(queries[0]?.get('actor_type')).toBe('staff')
    await userEvent.click(screen.getByRole('button', { name: 'Load more' }))

    expect(await screen.findByRole('cell', { name: 'org.resume' })).toBeInTheDocument()
    expect(queries[1]?.get('page_token')).toBe('next-1')
    expect(screen.queryByRole('button', { name: 'Load more' })).not.toBeInTheDocument()
  })

  it('sends the applied filters, with the times as UTC', async () => {
    const queries = stubAudit(() => onePage('org.suspend'))
    render(<AuditPage />)
    await screen.findByRole('cell', { name: 'org.suspend' })

    await userEvent.type(screen.getByLabelText('Organization ID'), ' org_1 ')
    await userEvent.selectOptions(screen.getByLabelText('Done by'), '')
    await userEvent.type(screen.getByLabelText('From (UTC)'), '2026-12-01T00:00')
    await userEvent.click(screen.getByRole('button', { name: 'Apply filters' }))

    await screen.findByRole('cell', { name: 'org.suspend' })
    const applied = queries.at(-1)
    expect(applied?.get('organization_id')).toBe('org_1')
    expect(applied?.has('actor_type')).toBe(false)
    expect(applied?.get('from')).toBe('2026-12-01T00:00:00Z')
  })

  it('shows why the log could not be read', async () => {
    stubAudit(
      () =>
        new Response(JSON.stringify({ reason: 'DENIED', detail: 'Not your role.' }), {
          status: 403,
        }),
    )
    render(<AuditPage />)

    expect(await screen.findByRole('alert')).toHaveTextContent('Not your role.')
  })
})
