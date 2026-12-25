'use client'

import { type ComponentProps, useId, useState } from 'react'
import { Button } from './ui'

export function TextAreaField({
  label,
  hint,
  ...area
}: ComponentProps<'textarea'> & { label: string; hint?: string }) {
  const id = useId()
  return (
    <div className="mb-3">
      <label htmlFor={id} className="mb-1 block text-sm font-medium text-neutral-900">
        {label}
      </label>
      <textarea
        id={id}
        rows={4}
        aria-describedby={hint ? `${id}-hint` : undefined}
        className="block w-full max-w-2xl rounded-md border border-neutral-500 bg-white p-3 text-neutral-950"
        {...area}
      />
      {hint ? (
        <p id={`${id}-hint`} className="mt-1 text-sm text-neutral-700">
          {hint}
        </p>
      ) : null}
    </div>
  )
}

/**
 * A button for something that cannot be undone: the first press asks, the
 * second one does it.
 */
export function ConfirmButton({
  label,
  subject,
  onConfirm,
  disabled,
}: {
  label: string
  /** What it applies to, for screen readers and the confirmation. */
  subject: string
  onConfirm: () => void
  disabled?: boolean
}) {
  const [asking, setAsking] = useState(false)
  if (!asking) {
    return (
      <Button
        disabled={disabled}
        onClick={() => {
          setAsking(true)
        }}
      >
        {label}
        <span className="sr-only"> {subject}</span>
      </Button>
    )
  }
  return (
    <span className="inline-flex flex-wrap gap-2">
      <Button
        tone="danger"
        disabled={disabled}
        onClick={() => {
          setAsking(false)
          onConfirm()
        }}
      >
        Confirm {label.toLowerCase()}
        <span className="sr-only"> {subject}</span>
      </Button>
      <Button
        onClick={() => {
          setAsking(false)
        }}
      >
        Keep
        <span className="sr-only"> {subject}</span>
      </Button>
    </span>
  )
}
