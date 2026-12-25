'use client'

import { Suspense, lazy, useState } from 'react'
import { ConfirmButton } from '@/components/form-controls'
import { Badge, Button, Card, ErrorNote, ListView, PageHeader, useAction } from '@/components/ui'
import { post } from '@/lib/api'
import type { CampaignDetail } from '@/lib/content-types'
import { formatDateTime } from '@/lib/format'
import { useAccess } from '@/lib/session'
import { usePagedList } from '@/lib/use-resource'

const CampaignForm = lazy(async () => ({
  default: (await import('@/components/campaigns/campaign-form')).CampaignForm,
}))
const ScheduleForm = lazy(async () => ({
  default: (await import('@/components/campaigns/schedule-form')).ScheduleForm,
}))

type Open =
  | { view: 'new' }
  | { view: 'edit'; campaign: CampaignDetail }
  | { view: 'schedule'; campaign: CampaignDetail }

const canPause = ['scheduled', 'fanning_out']
const canCancel = ['draft', 'scheduled', 'fanning_out', 'paused']

export default function CampaignsPage() {
  const canWrite = useAccess('campaigns') === 'write'
  const list = usePagedList<CampaignDetail>('/v1/campaigns')
  const [open, setOpen] = useState<Open>()
  const action = useAction()
  const done = () => {
    setOpen(undefined)
    list.reload()
  }
  const close = () => {
    setOpen(undefined)
  }
  const change = (campaign: CampaignDetail, step: 'pause' | 'resume' | 'cancel') =>
    action.run(async () => {
      await post(`/v1/campaigns/${campaign.id}/${step}`)
      done()
    })
  return (
    <>
      <PageHeader
        title="Campaigns"
        lead="Marketing sends to an audience. Every message passes the same send policy."
      >
        {canWrite ? (
          <Button
            tone="primary"
            onClick={() => {
              setOpen({ view: 'new' })
            }}
          >
            New campaign
          </Button>
        ) : null}
      </PageHeader>
      <Card title="Campaigns" actions={<Button onClick={list.reload}>Refresh</Button>}>
        <ErrorNote error={action.error} />
        <ListView
          list={list}
          caption="Campaigns"
          rowKey={(c) => c.id}
          empty="No campaigns yet."
          columns={[
            { header: 'Name', cell: (c) => c.name },
            {
              header: 'Status',
              cell: (c) => (
                <>
                  <Badge>{c.status}</Badge>
                  {c.failure_reason ? <span className="block">{c.failure_reason}</span> : null}
                </>
              ),
            },
            { header: 'Template', cell: (c) => <code>{c.template_slug}</code> },
            { header: 'Scheduled', cell: (c) => formatDateTime(c.scheduled_at) },
            {
              header: 'Sent',
              cell: (c) =>
                c.counts ? `${String(c.counts.sent)} of ${String(c.counts.total)}` : 'none',
            },
            {
              header: 'Actions',
              cell: (c) =>
                canWrite ? (
                  <span className="flex flex-wrap gap-2">
                    {c.status === 'draft' ? (
                      <>
                        <Button
                          onClick={() => {
                            setOpen({ view: 'edit', campaign: c })
                          }}
                        >
                          Edit<span className="sr-only"> {c.name}</span>
                        </Button>
                        <Button
                          onClick={() => {
                            setOpen({ view: 'schedule', campaign: c })
                          }}
                        >
                          Schedule<span className="sr-only"> {c.name}</span>
                        </Button>
                      </>
                    ) : null}
                    {canPause.includes(c.status) ? (
                      <Button disabled={action.busy} onClick={() => void change(c, 'pause')}>
                        Pause<span className="sr-only"> {c.name}</span>
                      </Button>
                    ) : null}
                    {c.status === 'paused' ? (
                      <Button disabled={action.busy} onClick={() => void change(c, 'resume')}>
                        Resume<span className="sr-only"> {c.name}</span>
                      </Button>
                    ) : null}
                    {canCancel.includes(c.status) ? (
                      <ConfirmButton
                        label="Cancel"
                        subject={c.name}
                        disabled={action.busy}
                        onConfirm={() => void change(c, 'cancel')}
                      />
                    ) : null}
                  </span>
                ) : (
                  'none'
                ),
            },
          ]}
        />
      </Card>
      <Suspense fallback={<p role="status">Loading…</p>}>
        {open?.view === 'new' || open?.view === 'edit' ? (
          <CampaignForm
            key={open.view === 'edit' ? open.campaign.id : 'new'}
            campaign={open.view === 'edit' ? open.campaign : undefined}
            onSaved={done}
            onClose={close}
          />
        ) : null}
        {open?.view === 'schedule' ? (
          <ScheduleForm
            key={open.campaign.id}
            campaign={open.campaign}
            onScheduled={done}
            onClose={close}
          />
        ) : null}
      </Suspense>
    </>
  )
}
