'use client'

import { type ReactNode, useEffect, useRef, useState } from 'react'
import {
  type Justification,
  justificationProblem,
  reasonHint,
  ticketHint,
} from '@/lib/justification'
import { Button, ErrorNote, Field, Notice, useAction } from './ui'

export type SummaryRow = readonly [label: string, value: string]

export interface Review {
  /** Exactly what will change, as label and value pairs. */
  rows: readonly SummaryRow[]
}

export interface ApplyContext extends Justification {
  /** One key per confirmed change: a repeated apply of the same change reuses it. */
  attemptKey: string
}

/**
 * Every staff write goes through this form: the fields of the change, then a
 * reason and a ticket (the API requires both), then a confirmation step that
 * lists exactly what will change. A destructive change also asks for a phrase
 * to be typed.
 */
export function ChangeForm({
  fields,
  review,
  reviewLabel,
  applyLabel,
  confirmPhrase,
  confirmPhraseLabel,
  danger = false,
  successMessage,
  onApply,
}: {
  fields: ReactNode
  /** Called when the person asks to review; returns the summary or what is wrong. */
  review: () => Review | { problem: string }
  reviewLabel: string
  applyLabel: string
  /** When set, the person must type exactly this before the change is applied. */
  confirmPhrase?: string
  confirmPhraseLabel?: string
  danger?: boolean
  successMessage: string
  onApply: (context: ApplyContext) => Promise<void>
}) {
  const [stage, setStage] = useState<'edit' | 'review' | 'done'>('edit')
  const [reason, setReason] = useState('')
  const [ticket, setTicket] = useState('')
  const [rows, setRows] = useState<readonly SummaryRow[]>([])
  const [problem, setProblem] = useState<string>()
  const [typed, setTyped] = useState('')
  const [attemptKey, setAttemptKey] = useState('')
  const action = useAction()
  const heading = useRef<HTMLHeadingElement>(null)

  useEffect(() => {
    if (stage === 'review') heading.current?.focus()
  }, [stage])

  function startReview() {
    const result = review()
    const issue = 'problem' in result ? result.problem : justificationProblem({ reason, ticket })
    if (issue) {
      setProblem(issue)
      return
    }
    if ('rows' in result) setRows(result.rows)
    setProblem(undefined)
    setTyped('')
    setAttemptKey(`staff-${crypto.randomUUID()}`)
    setStage('review')
  }

  if (stage === 'done') {
    return (
      <Notice tone="success" title={successMessage}>
        <Button
          onClick={() => {
            setReason('')
            setTicket('')
            setStage('edit')
          }}
        >
          Make another change
        </Button>
      </Notice>
    )
  }

  if (stage === 'review') {
    const phraseMatches = confirmPhrase === undefined || typed === confirmPhrase
    return (
      <section
        aria-labelledby="confirm-heading"
        className="rounded-md border-2 border-neutral-900 p-4"
      >
        <h3
          id="confirm-heading"
          ref={heading}
          tabIndex={-1}
          className="mb-2 text-base font-semibold text-neutral-950"
        >
          Confirm: this is what will change
        </h3>
        <ErrorNote error={action.error} />
        <dl className="mb-3 grid grid-cols-[max-content_1fr] gap-x-4 gap-y-1 text-sm">
          {[...rows, ['Reason', reason] as const, ['Ticket', ticket] as const].map(
            ([label, value]) => (
              <div key={label} className="contents">
                <dt className="font-medium text-neutral-700">{label}</dt>
                <dd className="break-words whitespace-pre-wrap text-neutral-950">{value}</dd>
              </div>
            ),
          )}
        </dl>
        {confirmPhrase !== undefined ? (
          <Field
            label={confirmPhraseLabel ?? `Type ${confirmPhrase} to confirm`}
            value={typed}
            autoComplete="off"
            spellCheck={false}
            onChange={(event) => {
              setTyped(event.target.value)
            }}
          />
        ) : null}
        <div className="flex flex-wrap gap-2">
          <Button
            tone={danger ? 'danger' : 'primary'}
            disabled={action.busy || !phraseMatches}
            onClick={() => {
              void action
                .run(() => onApply({ reason, ticket, attemptKey }))
                .then((ok) => {
                  if (ok) setStage('done')
                })
            }}
          >
            {applyLabel}
          </Button>
          <Button
            disabled={action.busy}
            onClick={() => {
              setStage('edit')
            }}
          >
            Back
          </Button>
        </div>
      </section>
    )
  }

  return (
    <form
      onSubmit={(event) => {
        event.preventDefault()
        startReview()
      }}
    >
      {problem ? <Notice tone="error">{problem}</Notice> : null}
      {fields}
      <Field
        label="Reason"
        value={reason}
        maxLength={200}
        autoComplete="off"
        required
        hint={reasonHint}
        onChange={(event) => {
          setReason(event.target.value)
        }}
      />
      <Field
        label="Ticket"
        value={ticket}
        maxLength={64}
        autoComplete="off"
        required
        hint={ticketHint}
        onChange={(event) => {
          setTicket(event.target.value)
        }}
      />
      <Button type="submit" tone={danger ? 'danger' : 'primary'}>
        {reviewLabel}
      </Button>
    </form>
  )
}
