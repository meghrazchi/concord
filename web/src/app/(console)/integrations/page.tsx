'use client'

import { Card, ListView, Loading, NotAvailable, PageHeader } from '@/components/ui'
import { get } from '@/lib/api'
import type { Page } from '@/lib/api'
import { formatDateTime } from '@/lib/format'
import { useResource, usePagedList } from '@/lib/use-resource'

interface DnsProvider {
  name: string
  title: string
}
interface DnsConnection {
  id: string
  provider: string
  zone: string
  status: string
  last_applied_at: string | null
}

export default function IntegrationsPage() {
  const providers = useResource<Page<DnsProvider>>('dns-providers', (signal) =>
    get<Page<DnsProvider>>('/v1/dns-providers', undefined, signal),
  )
  const connections = usePagedList<DnsConnection>('/v1/dns-connections')
  return (
    <>
      <PageHeader
        title="Integrations"
        lead="DNS providers Concord can publish your records to, and agent access."
      />
      <Card title="Available DNS providers">
        <Loading resource={providers}>
          {(page) => (
            <ul className="list-disc pl-5">
              {page.data.map((p) => (
                <li key={p.name}>{p.title}</li>
              ))}
            </ul>
          )}
        </Loading>
        <p className="mt-3 text-sm text-neutral-700">
          Connect a provider to a domain through the API or concordctl; the credentials are
          write-only.
        </p>
      </Card>
      <Card title="Connections">
        <ListView
          list={connections}
          caption="DNS connections"
          rowKey={(c) => c.id}
          empty="No DNS connections."
          columns={[
            { header: 'Provider', cell: (c) => c.provider },
            { header: 'Zone', cell: (c) => c.zone },
            { header: 'Status', cell: (c) => c.status },
            { header: 'Last applied', cell: (c) => formatDateTime(c.last_applied_at) },
          ]}
        />
      </Card>
      <NotAvailable title="MCP and agent access">
        Authorized MCP clients and their grants are not listed in the console yet.
      </NotAvailable>
    </>
  )
}
