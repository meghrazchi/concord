'use client'

import { useState } from 'react'
import { ChangeForm } from '@/components/change-form'
import { Badge, Button, Card, DataTable, ErrorNote, Field, Notice } from '@/components/ui'
import { get, post } from '@/lib/api'
import { formatMinorUnits, formatTime, toInteger, utcTimeOf } from '@/lib/format'
import { useSession } from '@/lib/session'
import type { CreditEntry, CreditEntryResult, CreditLedger } from '@/lib/types'
import { useResource } from '@/lib/use-resource'

const pageSize = 50

/** The ledger loaded page by page: the newest page by key, later pages on request. */
function useLedger(org: string) {
  const first = useResource<CreditLedger>(`credits:${org}`, (signal) =>
    get<CreditLedger>(`/organizations/${org}/credits`, { page_size: pageSize }, signal),
  )
  const [later, setLater] = useState<{
    base: CreditLedger
    entries: CreditEntry[]
    next?: string
  }>()
  const [loadingMore, setLoadingMore] = useState(false)
  const [moreError, setMoreError] = useState<unknown>()
  const extension = later?.base === first.data ? later : undefined
  const next = extension ? extension.next : first.data?.next_page_token
  return {
    ledger: first.data,
    entries: [...(first.data?.entries ?? []), ...(extension?.entries ?? [])],
    nextPageToken: next,
    error: first.error ?? moreError,
    loading: first.loading || loadingMore,
    reload: first.reload,
    more: () => {
      const base = first.data
      if (!base || !next) return
      setLoadingMore(true)
      setMoreError(undefined)
      get<CreditLedger>(`/organizations/${org}/credits`, { page_size: pageSize, page_token: next })
        .then((page) => {
          setLater({
            base,
            entries: [...(extension?.entries ?? []), ...(page.entries ?? [])],
            next: page.next_page_token,
          })
        })
        .catch((failure: unknown) => {
          setMoreError(failure)
        })
        .finally(() => {
          setLoadingMore(false)
        })
    },
  }
}

function GrantForm({
  org,
  currency,
  onDone,
}: {
  org: string
  currency: string
  onDone: () => void
}) {
  const [amount, setAmount] = useState('')
  const [expires, setExpires] = useState('')
  return (
    <ChangeForm
      fields={
        <>
          <Field
            label="Amount (smallest currency unit)"
            inputMode="numeric"
            value={amount}
            hint={`For example 2500 is ${formatMinorUnits(2500, currency)}. The core caps a single grant.`}
            autoComplete="off"
            onChange={(event) => {
              setAmount(event.target.value)
            }}
          />
          <Field
            label="Gift expires (UTC, optional)"
            type="datetime-local"
            value={expires}
            onChange={(event) => {
              setExpires(event.target.value)
            }}
          />
        </>
      }
      review={() => {
        if (!/^[1-9]\d{0,12}$/.test(amount))
          return { problem: 'The amount is a positive whole number.' }
        return {
          rows: [
            ['Organization', org],
            ['Action', 'Grant a gift credit'],
            ['Amount', `${formatMinorUnits(Number(amount), currency)} (${amount} ${currency})`],
            ['Expires', expires ? (utcTimeOf(expires) ?? 'invalid') : 'never'],
          ],
        }
      }}
      reviewLabel="Review grant"
      applyLabel="Grant credit"
      successMessage="The credit is granted."
      onApply={async ({ reason, ticket, attemptKey }) => {
        await post<CreditEntryResult>(`/organizations/${org}/credits/grants`, {
          amount: Number(amount),
          reason,
          ticket,
          idempotency_key: attemptKey,
          ...(expires ? { expires_at: utcTimeOf(expires) } : {}),
        })
        onDone()
      }}
    />
  )
}

function ReverseForm({
  org,
  entry,
  onDone,
}: {
  org: string
  entry: CreditEntry
  onDone: () => void
}) {
  return (
    <ChangeForm
      fields={
        <p className="mb-3">
          Reverse entry {entry.id}. A reversing entry is added; the original stays in the ledger.
        </p>
      }
      review={() => ({
        rows: [
          ['Organization', org],
          ['Action', 'Reverse a credit entry'],
          ['Entry', entry.id],
          ['Kind', entry.kind],
          ['Amount of the entry', formatMinorUnits(toInteger(entry.amount), entry.currency)],
        ],
      })}
      reviewLabel="Review reversal"
      applyLabel="Reverse entry"
      danger
      confirmPhrase={entry.id}
      successMessage={`Entry ${entry.id} is reversed.`}
      onApply={async ({ reason, ticket, attemptKey }) => {
        await post<CreditEntryResult>(`/organizations/${org}/credits/${entry.id}/reverse`, {
          reason,
          ticket,
          idempotency_key: attemptKey,
        })
        onDone()
      }}
    />
  )
}

export function CreditsSection({ org }: { org: string }) {
  const { can } = useSession()
  const canWrite = can('admin:credits.write')
  const { ledger, entries, nextPageToken, error, loading, reload, more } = useLedger(org)
  const [reversing, setReversing] = useState<CreditEntry>()
  const currency = ledger?.currency ?? 'usd'
  const reversed = new Set(entries.map((e) => e.reverses).filter(Boolean))
  return (
    <>
      <Card title="Credits">
        <ErrorNote error={error} />
        {ledger ? (
          <p className="mb-3">
            Balance: <strong>{formatMinorUnits(toInteger(ledger.balance), currency)}</strong>
            {ledger.next_expiry_time
              ? `, of which ${formatMinorUnits(toInteger(ledger.next_expiry_amount), currency)} expires ${formatTime(ledger.next_expiry_time)}`
              : ''}
          </p>
        ) : loading ? (
          <p role="status">Loading…</p>
        ) : null}
        <DataTable
          caption={`Credit ledger of ${org}, newest first`}
          empty="The ledger is empty."
          rows={entries}
          rowKey={(row) => row.id}
          columns={[
            { header: 'Entry', cell: (row) => <code>{row.id}</code> },
            { header: 'Kind', cell: (row) => <Badge>{row.kind}</Badge> },
            {
              header: 'Amount',
              cell: (row) => formatMinorUnits(toInteger(row.amount), row.currency),
            },
            {
              header: 'Balance after',
              cell: (row) => formatMinorUnits(toInteger(row.balance_after), row.currency),
            },
            { header: 'By', cell: (row) => row.actor_type },
            { header: 'Reason', cell: (row) => row.reason ?? '' },
            { header: 'When', cell: (row) => formatTime(row.create_time) },
            ...(canWrite
              ? [
                  {
                    header: 'Change',
                    cell: (row: CreditEntry) =>
                      row.kind === 'reversal' || reversed.has(row.id) ? (
                        <span className="text-neutral-700">
                          {row.kind === 'reversal' ? 'a reversal' : 'reversed'}
                        </span>
                      ) : (
                        <Button
                          aria-label={`Reverse entry ${row.id}`}
                          onClick={() => {
                            setReversing(row)
                          }}
                        >
                          Reverse
                        </Button>
                      ),
                  },
                ]
              : []),
          ]}
        />
        {nextPageToken ? (
          <div className="mt-3">
            <Button onClick={more} disabled={loading}>
              Load more
            </Button>
          </div>
        ) : null}
      </Card>
      {reversing ? (
        <Card title={`Reverse ${reversing.id}`}>
          <ReverseForm
            key={reversing.id}
            org={org}
            entry={reversing}
            onDone={() => {
              reload()
            }}
          />
        </Card>
      ) : null}
      {canWrite ? (
        <Card title="Grant a gift credit">
          <GrantForm org={org} currency={currency} onDone={reload} />
        </Card>
      ) : (
        <Notice>Your role can read credits but not grant or reverse them.</Notice>
      )}
    </>
  )
}
