'use client'

import { Suspense, lazy, useState } from 'react'
import { SettingsPanel } from '@/components/settings-panel'
import {
  Button,
  Card,
  ErrorNote,
  Field,
  Loading,
  Notice,
  PageHeader,
  SelectField,
  useAction,
} from '@/components/ui'
import { type Page, get, post, userError } from '@/lib/api'
import { daysAgoUtc, formatNumber } from '@/lib/format'
import { stripeUrl } from '@/lib/stripe'
import { useAccess } from '@/lib/session'
import type { Setting, Usage } from '@/lib/types'
import { useResource } from '@/lib/use-resource'

const Credits = lazy(async () => ({
  default: (await import('@/components/billing/credits')).Credits,
}))

export default function BillingPage() {
  const canWrite = useAccess('billing') === 'write'
  const usage = useResource<Usage>('billing-usage', (signal) =>
    get<Usage>('/v1/usage', { from: daysAgoUtc(30) }, signal),
  )
  const plan = useResource<string | undefined>('billing-plan', async (signal) => {
    const page = await get<Page<Setting>>('/v1/settings', { limit: 100 }, signal)
    return page.data.find((s) => s.plan)?.plan ?? undefined
  })
  const [planName, setPlanName] = useState('')
  const [interval, setInterval] = useState('monthly')
  const action = useAction()
  const open = (path: string, body?: unknown) =>
    action.run(async () => {
      const session = await post<{ url: string }>(path, body)
      const target = stripeUrl(session.url)
      if (!target)
        throw userError('The billing provider returned an address that is not a Stripe page.')
      window.location.assign(target)
    })
  return (
    <>
      <PageHeader
        title="Billing and usage"
        lead="Your plan, usage and the Stripe pages where you pay. Concord never sees card data."
      />
      <Card title="Plan">
        <Loading resource={plan}>
          {(name) => (
            <p>
              {name ? (
                <>
                  Your plan is <strong>{name}</strong>.
                </>
              ) : (
                'No plan is assigned to this organization.'
              )}
            </p>
          )}
        </Loading>
      </Card>
      <Card title="Usage, last 30 days">
        <Loading resource={usage}>
          {(report) => (
            <dl className="grid grid-cols-2 gap-3 md:grid-cols-4">
              {(
                [
                  ['Accepted', report.totals.accepted],
                  ['Delivered', report.totals.delivered],
                  ['Bounced', report.totals.bounced],
                  ['Suppressed', report.totals.suppressed],
                ] as const
              ).map(([label, value]) => (
                <div key={label} className="rounded-md border border-neutral-300 p-3">
                  <dt className="text-sm text-neutral-700">{label}</dt>
                  <dd className="text-2xl font-bold">{formatNumber(value)}</dd>
                </div>
              ))}
            </dl>
          )}
        </Loading>
      </Card>
      {canWrite ? (
        <>
          <Card title="Payment">
            <ErrorNote error={action.error} />
            <p className="mb-3">
              Change payment methods, read invoices or cancel on the Stripe customer portal.
            </p>
            <Button
              tone="primary"
              disabled={action.busy}
              onClick={() => void open('/v1/billing/portal')}
            >
              Open the Stripe customer portal
            </Button>
          </Card>
          <Card title="Change plan">
            <form
              onSubmit={(event) => {
                event.preventDefault()
                void open('/v1/billing/checkout', { plan: planName, interval })
              }}
            >
              <Field
                label="Plan"
                value={planName}
                onChange={(e) => {
                  setPlanName(e.target.value)
                }}
                required
                hint="The plan name, for example growth."
              />
              <SelectField
                label="Billing interval"
                value={interval}
                onChange={(e) => {
                  setInterval(e.target.value)
                }}
                options={[
                  { value: 'monthly', label: 'Monthly' },
                  { value: 'yearly', label: 'Yearly' },
                ]}
              />
              <Button type="submit" disabled={action.busy}>
                Continue to Stripe Checkout
              </Button>
            </form>
            <Notice>The plan changes only after Stripe confirms the payment.</Notice>
          </Card>
          <SettingsPanel categoryPrefix="billing." title="Billing settings" canWrite={false} />
        </>
      ) : null}
      <Suspense fallback={<p role="status">Loading…</p>}>
        <Credits canPurchase={canWrite} />
      </Suspense>
    </>
  )
}
