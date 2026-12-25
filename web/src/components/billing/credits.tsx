'use client'

import { useState } from 'react'
import {
  Button,
  Card,
  ErrorNote,
  Field,
  ListView,
  Loading,
  Notice,
  useAction,
} from '@/components/ui'
import { get, post, userError } from '@/lib/api'
import type { CreditBalance, CreditEntry } from '@/lib/content-types'
import { formatDateTime } from '@/lib/format'
import { formatMoney, toMinorUnits } from '@/lib/money'
import { stripeUrl } from '@/lib/stripe'
import { usePagedList, useResource } from '@/lib/use-resource'

export function Credits({ canPurchase }: { canPurchase: boolean }) {
  const balance = useResource<CreditBalance>('credits', (signal) =>
    get<CreditBalance>('/v1/credits', undefined, signal),
  )
  const ledger = usePagedList<CreditEntry>('/v1/credits/ledger')
  const [amount, setAmount] = useState('')
  const action = useAction()
  return (
    <>
      <Card title="Credit balance">
        <Loading resource={balance}>
          {(credits) => (
            <>
              <p className="text-2xl font-bold">{formatMoney(credits.balance, credits.currency)}</p>
              {credits.next_expiry_at ? (
                <p className="text-neutral-700">
                  {formatMoney(credits.next_expiry_amount, credits.currency)} expires on{' '}
                  {formatDateTime(credits.next_expiry_at)}.
                </p>
              ) : null}
              {canPurchase ? (
                <form
                  className="mt-4"
                  onSubmit={(event) => {
                    event.preventDefault()
                    void action.run(async () => {
                      const session = await post<{ url: string }>('/v1/billing/credits/checkout', {
                        amount: toMinorUnits(amount),
                      })
                      const target = stripeUrl(session.url)
                      if (!target)
                        throw userError(
                          'The billing provider returned an address that is not a Stripe page.',
                        )
                      window.location.assign(target)
                    })
                  }}
                >
                  <ErrorNote error={action.error} />
                  <Field
                    label={`Amount to buy (${credits.currency.toUpperCase()})`}
                    type="number"
                    min="1"
                    step="0.01"
                    value={amount}
                    required
                    onChange={(e) => {
                      setAmount(e.target.value)
                    }}
                  />
                  <Button type="submit" disabled={action.busy}>
                    Buy credits on Stripe
                  </Button>
                  <Notice>Credits appear only after Stripe confirms the payment.</Notice>
                </form>
              ) : null}
            </>
          )}
        </Loading>
      </Card>
      <Card title="Credit ledger">
        <ListView
          list={ledger}
          caption="Credit ledger"
          rowKey={(e) => e.id}
          empty="No credit entries yet."
          columns={[
            { header: 'Date', cell: (e) => formatDateTime(e.created_at) },
            { header: 'Kind', cell: (e) => e.kind },
            { header: 'Amount', cell: (e) => formatMoney(e.amount, e.currency) },
            { header: 'Balance after', cell: (e) => formatMoney(e.balance_after, e.currency) },
            { header: 'Reason', cell: (e) => e.reason },
          ]}
        />
      </Card>
    </>
  )
}
