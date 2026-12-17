import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import { type ApplyContext, ChangeForm } from '@/components/change-form'
import { DataTable, ErrorNote, NotAvailable } from '@/components/ui'
import { ApiError } from '@/lib/api'

function renderForm(overrides: Partial<Parameters<typeof ChangeForm>[0]> = {}) {
  const onApply = vi.fn<(context: ApplyContext) => Promise<void>>().mockResolvedValue()
  render(
    <ChangeForm
      fields={<p>The fields</p>}
      review={() => ({ rows: [['Organization', 'org_1']] })}
      reviewLabel="Review it"
      applyLabel="Apply it"
      successMessage="It is done."
      onApply={onApply}
      {...overrides}
    />,
  )
  return onApply
}

async function fillReasonAndTicket(user: ReturnType<typeof userEvent.setup>) {
  await user.type(screen.getByLabelText('Reason'), 'Customer asked for it')
  await user.type(screen.getByLabelText('Ticket'), 'SUP-1')
}

describe('ChangeForm: every write has a reason, a ticket and a confirmation', () => {
  it('sends nothing until the confirmation step is confirmed, then sends what was reviewed', async () => {
    const user = userEvent.setup()
    const onApply = renderForm()
    await fillReasonAndTicket(user)
    await user.click(screen.getByRole('button', { name: 'Review it' }))
    expect(onApply).not.toHaveBeenCalled()
    const confirm = screen.getByRole('region', { name: 'Confirm: this is what will change' })
    expect(within(confirm).getByText('org_1')).toBeInTheDocument()
    expect(within(confirm).getByText('Customer asked for it')).toBeInTheDocument()
    expect(within(confirm).getByText('SUP-1')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Apply it' }))
    expect(onApply).toHaveBeenCalledTimes(1)
    expect(onApply.mock.calls[0]?.[0]).toMatchObject({
      reason: 'Customer asked for it',
      ticket: 'SUP-1',
    })
    expect(await screen.findByText('It is done.')).toBeInTheDocument()
  })

  it('gives each reviewed change its own idempotency key and keeps it across a retry', async () => {
    const user = userEvent.setup()
    const onApply = renderForm()
    onApply.mockRejectedValueOnce(new ApiError(503, 'UNAVAILABLE', 'Try again.'))
    await fillReasonAndTicket(user)
    await user.click(screen.getByRole('button', { name: 'Review it' }))
    await user.click(screen.getByRole('button', { name: 'Apply it' }))
    expect(await screen.findByRole('alert')).toHaveTextContent('Try again.')
    await user.click(screen.getByRole('button', { name: 'Apply it' }))
    await waitFor(() => {
      expect(onApply).toHaveBeenCalledTimes(2)
    })
    const [first, second] = onApply.mock.calls.map((call) => call[0].attemptKey)
    expect(first).toMatch(/^staff-/)
    expect(second).toBe(first)
  })

  it('refuses a missing or invalid reason or ticket before the confirmation step', async () => {
    const user = userEvent.setup()
    renderForm()
    await user.type(screen.getByLabelText('Reason'), 'mail ada@example.test')
    await user.type(screen.getByLabelText('Ticket'), 'SUP-1')
    await user.click(screen.getByRole('button', { name: 'Review it' }))
    expect(screen.getByRole('alert')).toHaveTextContent('The reason is required')
    expect(screen.queryByRole('region', { name: /Confirm/ })).not.toBeInTheDocument()
  })

  it('shows what is wrong with the change itself instead of the confirmation', async () => {
    const user = userEvent.setup()
    renderForm({ review: () => ({ problem: 'Enter a whole number.' }) })
    await fillReasonAndTicket(user)
    await user.click(screen.getByRole('button', { name: 'Review it' }))
    expect(screen.getByRole('alert')).toHaveTextContent('Enter a whole number.')
  })

  it('keeps a destructive change disabled until the phrase is typed exactly', async () => {
    const user = userEvent.setup()
    const onApply = renderForm({ danger: true, confirmPhrase: 'org_1' })
    await fillReasonAndTicket(user)
    await user.click(screen.getByRole('button', { name: 'Review it' }))
    const apply = screen.getByRole('button', { name: 'Apply it' })
    expect(apply).toBeDisabled()
    await user.type(screen.getByLabelText('Type org_1 to confirm'), 'org_')
    expect(apply).toBeDisabled()
    await user.type(screen.getByLabelText('Type org_1 to confirm'), '1')
    expect(apply).toBeEnabled()
    await user.click(apply)
    expect(onApply).toHaveBeenCalledTimes(1)
  })

  it('goes back to the fields with what was typed', async () => {
    const user = userEvent.setup()
    renderForm()
    await fillReasonAndTicket(user)
    await user.click(screen.getByRole('button', { name: 'Review it' }))
    await user.click(screen.getByRole('button', { name: 'Back' }))
    expect(screen.getByLabelText('Reason')).toHaveValue('Customer asked for it')
  })
})

describe('text from tenants and the API is rendered as text, never as markup', () => {
  const hostile = '<img src=x onerror=alert(1)><script>alert(2)</script>'

  it('in a table cell', () => {
    const { container } = render(
      <DataTable
        caption="Disputes"
        columns={[{ header: 'Contact', cell: (row: { contact: string }) => row.contact }]}
        rows={[{ contact: hostile }]}
        rowKey={(row) => row.contact}
      />,
    )
    expect(screen.getByRole('cell')).toHaveTextContent(hostile)
    expect(container.querySelector('img, script')).toBeNull()
  })

  it('in an error from the API', () => {
    const { container } = render(<ErrorNote error={new ApiError(400, 'X', hostile, 'req_<b>')} />)
    expect(screen.getByRole('alert')).toHaveTextContent(hostile)
    expect(container.querySelector('img, script, b')).toBeNull()
  })
})

describe('menus without a backing', () => {
  it('say so', () => {
    render(<NotAvailable title="Audit">No operation behind it.</NotAvailable>)
    expect(screen.getByText('Audit is not available yet')).toBeInTheDocument()
  })
})
