'use client'

import { useState } from 'react'
import { ChangeForm } from '@/components/change-form'
import {
  Button,
  Card,
  DataTable,
  ErrorNote,
  NotAvailable,
  Notice,
  PageHeader,
  useAction,
} from '@/components/ui'
import { post } from '@/lib/api'
import { useSession } from '@/lib/session'
import type { BillingDrift, BillingSyncResult } from '@/lib/types'

function DriftTable({ caption, rows }: { caption: string; rows: BillingDrift[] }) {
  return (
    <DataTable
      caption={caption}
      empty="No difference."
      rows={rows}
      rowKey={(row) => `${row.plan}:${row.kind}:${row.detail}`}
      columns={[
        { header: 'Plan', cell: (row) => row.plan },
        { header: 'Difference', cell: (row) => row.kind },
        { header: 'Detail', cell: (row) => row.detail },
      ]}
    />
  )
}

export default function PlansPage() {
  const { can } = useSession()
  const [dryRun, setDryRun] = useState<BillingSyncResult>()
  const [applied, setApplied] = useState<BillingSyncResult>()
  const check = useAction()
  const methodDrift = dryRun?.drift ?? []
  const priceDrift = dryRun?.price_drift ?? []
  const differences = methodDrift.length + priceDrift.length
  return (
    <>
      <PageHeader
        title="Plans and pricing"
        lead="Keep the billing provider's payment methods and prices equal to the plan catalog."
      />
      <NotAvailable title="The plan and price list">
        The core has no operation to read plans and their prices. The sync below reports what
        differs at the billing provider. An organization's plan is changed on its Tenants page.
      </NotAvailable>
      {can('admin:billing.sync') ? (
        <>
          <Card title="Step 1: compare with the billing provider (dry run)">
            <p className="mb-3">A dry run changes nothing. It lists what a sync would change.</p>
            <ErrorNote error={check.error} />
            <Button
              tone="primary"
              disabled={check.busy}
              onClick={() => {
                setApplied(undefined)
                void check.run(async () => {
                  setDryRun(
                    await post<BillingSyncResult>('/billing/payment-methods/sync', {
                      dry_run: true,
                    }),
                  )
                })
              }}
            >
              Run the dry run
            </Button>
            {dryRun ? (
              <div className="mt-4">
                <h3 className="mb-1 font-semibold">Payment methods</h3>
                <DriftTable caption="Payment method differences" rows={methodDrift} />
                <h3 className="mt-4 mb-1 font-semibold">Prices</h3>
                <DriftTable caption="Price differences" rows={priceDrift} />
              </div>
            ) : null}
          </Card>
          <Card title="Step 2: apply the sync">
            {!dryRun ? (
              <Notice>
                Run the dry run first: the sync can be applied only after you have seen it.
              </Notice>
            ) : differences === 0 ? (
              <Notice>The dry run found no difference, so there is nothing to apply.</Notice>
            ) : (
              <ChangeForm
                fields={
                  <p className="mb-3">
                    Apply the {differences} difference{differences === 1 ? '' : 's'} of the dry run.
                    A changed price creates a new price that takes the lookup key; the old one is
                    archived.
                  </p>
                }
                review={() => ({
                  rows: [
                    ['Action', 'Sync the billing provider with the plan catalog'],
                    ['Payment method differences', String(methodDrift.length)],
                    ['Price differences', String(priceDrift.length)],
                  ],
                })}
                reviewLabel="Review sync"
                applyLabel="Apply the sync"
                danger
                confirmPhrase="sync"
                successMessage="The sync is applied."
                onApply={async ({ reason, ticket }) => {
                  setApplied(
                    await post<BillingSyncResult>('/billing/payment-methods/sync', {
                      dry_run: false,
                      reason,
                      ticket,
                    }),
                  )
                  setDryRun(undefined)
                }}
              />
            )}
            {applied ? (
              <Notice tone="success" title="Applied">
                {(applied.drift ?? []).length} payment method and{' '}
                {(applied.price_drift ?? []).length} price difference(s) were reported as changed.
              </Notice>
            ) : null}
          </Card>
        </>
      ) : (
        <Notice>Your role cannot run the billing sync.</Notice>
      )}
    </>
  )
}
