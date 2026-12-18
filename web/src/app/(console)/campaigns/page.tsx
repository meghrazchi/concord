'use client'

import { Badge, Card, ListView, PageHeader } from '@/components/ui'
import { formatDateTime } from '@/lib/format'
import type { Campaign } from '@/lib/types'
import { usePagedList } from '@/lib/use-resource'

export default function CampaignsPage() {
  const list = usePagedList<Campaign>('/v1/campaigns')
  return (
    <>
      <PageHeader
        title="Campaigns"
        lead="Marketing sends to an audience. Creating, scheduling and pausing campaigns is available through the API and SDK; the console lists them for now."
      />
      <Card title="Campaigns">
        <ListView
          list={list}
          caption="Campaigns"
          rowKey={(c) => c.id}
          empty="No campaigns yet."
          columns={[
            { header: 'Name', cell: (c) => c.name },
            { header: 'Status', cell: (c) => <Badge>{c.status}</Badge> },
            { header: 'Template', cell: (c) => <code>{c.template_slug}</code> },
            { header: 'Scheduled', cell: (c) => formatDateTime(c.scheduled_at) },
            {
              header: 'Sent',
              cell: (c) =>
                c.counts ? `${String(c.counts.sent)} of ${String(c.counts.total)}` : 'none',
            },
          ]}
        />
      </Card>
    </>
  )
}
