'use client'

import { useState } from 'react'
import { ChangeForm } from '@/components/change-form'
import {
  Badge,
  Button,
  Card,
  DataTable,
  ErrorNote,
  Loading,
  PageHeader,
  SelectField,
} from '@/components/ui'
import { get, post } from '@/lib/api'
import { enumName, formatTime, orElse } from '@/lib/format'
import { useSession } from '@/lib/session'
import type { DisputeDetail, DisputeList, StaffDomainDispute } from '@/lib/types'
import { useResource } from '@/lib/use-resource'

const statuses = [
  { value: '', label: 'All' },
  { value: 'open', label: 'Open' },
  { value: 'transferred', label: 'Transferred' },
  { value: 'rejected', label: 'Rejected' },
]

const statusOf = (value: string | undefined) => enumName(value, 'DOMAIN_DISPUTE_STATUS_')
const evidenceOf = (value: string | undefined) => enumName(value, 'DISPUTE_EVIDENCE_')

function ResolveForm({ detail, onDone }: { detail: DisputeDetail; onDone: () => void }) {
  const { dispute } = detail.dispute
  const [decision, setDecision] = useState('reject')
  return (
    <ChangeForm
      fields={
        <SelectField
          label="Decision"
          value={decision}
          onChange={(event) => {
            setDecision(event.target.value)
          }}
          options={[
            { value: 'reject', label: 'Reject: close the dispute, change nothing else' },
            {
              value: 'transfer',
              label: 'Transfer: move the name to the organization that opened it',
            },
          ]}
        />
      }
      review={() => ({
        rows: [
          ['Dispute', dispute.id],
          ['Domain', dispute.name],
          ['Opened by', detail.dispute.org_id],
          [
            'Decision',
            decision === 'transfer'
              ? `Transfer ${dispute.name} to ${detail.dispute.org_id}; the current owner loses it`
              : 'Reject the dispute',
          ],
        ],
      })}
      reviewLabel="Review decision"
      applyLabel={decision === 'transfer' ? 'Transfer the domain' : 'Reject the dispute'}
      danger={decision === 'transfer'}
      confirmPhrase={decision === 'transfer' ? dispute.name : undefined}
      successMessage={`Dispute ${dispute.id} is decided.`}
      onApply={async ({ reason, ticket }) => {
        await post(`/domain-disputes/${dispute.id}/resolve`, { decision, reason, ticket })
        onDone()
      }}
    />
  )
}

function Detail({ id, onChanged }: { id: string; onChanged: () => void }) {
  const { can } = useSession()
  // The form stays on screen after a decision so its confirmation is read.
  const [justDecided, setJustDecided] = useState(false)
  const detail = useResource<DisputeDetail>(`dispute:${id}`, (signal) =>
    get<DisputeDetail>(`/domain-disputes/${id}`, undefined, signal),
  )
  return (
    <Card title={`Dispute ${id}`}>
      <Loading resource={detail}>
        {(data) => (
          <>
            <dl className="mb-4 grid grid-cols-[max-content_1fr] gap-x-4 gap-y-1 text-sm">
              {(
                [
                  ['Domain', data.dispute.dispute.name],
                  ['Status', statusOf(data.dispute.dispute.status)],
                  ['Opened by', data.dispute.org_id],
                  ['Opened', formatTime(data.dispute.dispute.create_time)],
                  ['Registered now', data.domain_exists ? 'yes' : 'no'],
                  ['Owner', orElse(data.owner_org_id, 'none')],
                  ['Domain verified before', data.domain_verified ? 'yes' : 'no'],
                  ["Opener's token at _concord", evidenceOf(data.opener_evidence)],
                  ["Owner's token at _concord", evidenceOf(data.owner_evidence)],
                  ['Decided by', orElse(data.dispute.resolved_by, 'not decided')],
                  ['Decision reason', orElse(data.dispute.reason, 'none')],
                  ['Decision ticket', orElse(data.dispute.ticket, 'none')],
                ] as const
              ).map(([label, value]) => (
                <div key={label} className="contents">
                  <dt className="font-medium text-neutral-700">{label}</dt>
                  <dd>{value}</dd>
                </div>
              ))}
            </dl>
            <h3 className="mb-1 text-sm font-semibold">How the opener asked to be reached</h3>
            <p className="mb-4 rounded border border-neutral-300 bg-neutral-50 p-2 text-sm break-words whitespace-pre-wrap">
              {orElse(data.dispute.contact, 'Nothing given.')}
            </p>
            {can('admin:disputes.resolve') &&
            (justDecided || statusOf(data.dispute.dispute.status) === 'open') ? (
              <ResolveForm
                detail={data}
                onDone={() => {
                  setJustDecided(true)
                  detail.reload()
                  onChanged()
                }}
              />
            ) : null}
          </>
        )}
      </Loading>
    </Card>
  )
}

export default function DisputesPage() {
  const [status, setStatus] = useState('open')
  const [pages, setPages] = useState<{
    status: string
    rows: StaffDomainDispute[]
    next?: string
  }>()
  const [selected, setSelected] = useState<string>()
  const [loadError, setLoadError] = useState<unknown>()
  const first = useResource<DisputeList>(`disputes:${status}`, (signal) =>
    get<DisputeList>('/domain-disputes', { status, page_size: 50 }, signal),
  )
  const extra = pages?.status === status && first.data ? pages : undefined
  const rows = [...(first.data?.disputes ?? []), ...(extra?.rows ?? [])]
  const next = extra ? extra.next : first.data?.next_page_token
  return (
    <>
      <PageHeader
        title="Domains and disputes"
        lead="Decide domain disputes. Each side proves ownership with a token published at _concord.<domain>."
      />
      <Card title="Disputes">
        <SelectField
          label="Status"
          value={status}
          onChange={(event) => {
            setStatus(event.target.value)
            setPages(undefined)
          }}
          options={statuses}
        />
        <ErrorNote error={first.error ?? loadError} />
        {first.data ? (
          <DataTable
            caption="Domain disputes, oldest first"
            empty="No dispute has this status."
            rows={rows}
            rowKey={(row) => row.dispute.id}
            columns={[
              { header: 'Domain', cell: (row) => row.dispute.name },
              { header: 'Status', cell: (row) => <Badge>{statusOf(row.dispute.status)}</Badge> },
              { header: 'Opened by', cell: (row) => row.org_id },
              { header: 'Opened', cell: (row) => formatTime(row.dispute.create_time) },
              {
                header: 'Review',
                cell: (row) => (
                  <Button
                    aria-label={`Review the dispute of ${row.dispute.name}`}
                    onClick={() => {
                      setSelected(row.dispute.id)
                    }}
                  >
                    Review
                  </Button>
                ),
              },
            ]}
          />
        ) : first.error ? null : (
          <p role="status">Loading…</p>
        )}
        {next ? (
          <div className="mt-3">
            <Button
              onClick={() => {
                setLoadError(undefined)
                get<DisputeList>('/domain-disputes', { status, page_size: 50, page_token: next })
                  .then((page) => {
                    setPages({
                      status,
                      rows: [...(extra?.rows ?? []), ...(page.disputes ?? [])],
                      next: page.next_page_token,
                    })
                  })
                  .catch((failure: unknown) => {
                    setLoadError(failure)
                  })
              }}
            >
              Load more
            </Button>
          </div>
        ) : null}
      </Card>
      {selected ? <Detail key={selected} id={selected} onChanged={first.reload} /> : null}
    </>
  )
}
