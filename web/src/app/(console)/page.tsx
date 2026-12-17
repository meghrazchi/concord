'use client'

import { Card, ErrorNote, LinkButton, Loading, PageHeader } from '@/components/ui'
import { type Page, get } from '@/lib/api'
import { daysAgoUtc, formatNumber } from '@/lib/format'
import type { Domain, Reputation, Usage } from '@/lib/types'
import { useResource } from '@/lib/use-resource'

function Stat({ label, value }: { label: string; value: string }) {
  return (
    <div className="rounded-md border border-neutral-300 p-3">
      <dt className="text-sm text-neutral-700">{label}</dt>
      <dd className="text-2xl font-bold">{value}</dd>
    </div>
  )
}

export default function OverviewPage() {
  const usage = useResource<Usage>('overview-usage', (signal) =>
    get<Usage>('/v1/usage', { from: daysAgoUtc(30) }, signal),
  )
  const domains = useResource<Page<Domain>>('overview-domains', (signal) =>
    get<Page<Domain>>('/v1/domains', { limit: 100 }, signal),
  )
  const reputation = useResource<Reputation>('overview-reputation', (signal) =>
    get<Reputation>('/v1/reputation', undefined, signal),
  )

  const problems: string[] = []
  for (const domain of domains.data?.data ?? []) {
    if (domain.status !== 'active') problems.push(`Domain ${domain.name} is ${domain.status}.`)
  }
  for (const breaker of reputation.data?.breakers ?? []) {
    if (breaker.state !== 'closed')
      problems.push(
        `Sending is limited on the ${breaker.stream} stream (${breaker.scope}, ${breaker.state}).`,
      )
  }

  return (
    <>
      <PageHeader
        title="Overview"
        lead="Sending status, usage of the last 30 days and open problems."
      />
      <Card title="Usage, last 30 days">
        <Loading resource={usage}>
          {(report) => (
            <dl className="grid grid-cols-2 gap-3 md:grid-cols-4">
              <Stat label="Accepted" value={formatNumber(report.totals.accepted)} />
              <Stat label="Delivered" value={formatNumber(report.totals.delivered)} />
              <Stat label="Bounced" value={formatNumber(report.totals.bounced)} />
              <Stat label="Complained" value={formatNumber(report.totals.complained)} />
            </dl>
          )}
        </Loading>
      </Card>
      <Card title="Open problems" actions={<LinkButton href="/domains/">Domains</LinkButton>}>
        <ErrorNote error={domains.error ?? reputation.error} />
        {domains.data && reputation.data ? (
          problems.length === 0 ? (
            <p>No open problems.</p>
          ) : (
            <ul className="list-disc pl-5">
              {problems.map((problem) => (
                <li key={problem}>{problem}</li>
              ))}
            </ul>
          )
        ) : null}
      </Card>
    </>
  )
}
