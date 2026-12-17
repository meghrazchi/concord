'use client'

import { type ComponentProps, type ReactNode, useId, useState } from 'react'
import { ApiError } from '@/lib/api'
import type { Resource } from '@/lib/use-resource'

const buttonBase =
  'inline-flex min-h-10 items-center justify-center rounded-md px-4 py-2 text-sm font-semibold disabled:cursor-not-allowed disabled:opacity-50'
const buttonTone = {
  primary: 'bg-brand-amber text-black hover:bg-brand-yellow',
  secondary: 'border border-neutral-500 bg-white text-neutral-900 hover:bg-neutral-100',
  danger: 'bg-red-700 text-white hover:bg-red-800',
}

export function Button({
  tone = 'secondary',
  className = '',
  type = 'button',
  ...rest
}: ComponentProps<'button'> & { tone?: keyof typeof buttonTone }) {
  return (
    <button type={type} className={`${buttonBase} ${buttonTone[tone]} ${className}`} {...rest} />
  )
}

export function PageHeader({
  title,
  children,
  lead,
}: {
  title: string
  children?: ReactNode
  lead?: string
}) {
  return (
    <header className="mb-6 flex flex-wrap items-start justify-between gap-4">
      <div>
        <h1 className="text-2xl font-bold text-neutral-950">{title}</h1>
        {lead ? <p className="mt-1 max-w-2xl text-neutral-700">{lead}</p> : null}
      </div>
      {children ? <div className="flex flex-wrap gap-2">{children}</div> : null}
    </header>
  )
}

export function Card({
  title,
  children,
  actions,
}: {
  title?: string
  children: ReactNode
  actions?: ReactNode
}) {
  const headingId = useId()
  return (
    <section
      aria-labelledby={title ? headingId : undefined}
      className="mb-6 rounded-lg border border-neutral-300 bg-white p-5"
    >
      {title || actions ? (
        <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
          {title ? (
            <h2 id={headingId} className="text-lg font-semibold text-neutral-950">
              {title}
            </h2>
          ) : (
            <span />
          )}
          {actions}
        </div>
      ) : null}
      {children}
    </section>
  )
}

export function Field({
  label,
  hint,
  ...input
}: ComponentProps<'input'> & { label: string; hint?: string }) {
  const id = useId()
  return (
    <div className="mb-3">
      <label htmlFor={id} className="mb-1 block text-sm font-medium text-neutral-900">
        {label}
      </label>
      <input
        id={id}
        aria-describedby={hint ? `${id}-hint` : undefined}
        className="block min-h-10 w-full max-w-md rounded-md border border-neutral-500 bg-white px-3 py-2 text-neutral-950"
        {...input}
      />
      {hint ? (
        <p id={`${id}-hint`} className="mt-1 text-sm text-neutral-700">
          {hint}
        </p>
      ) : null}
    </div>
  )
}

export function SelectField({
  label,
  options,
  ...select
}: ComponentProps<'select'> & {
  label: string
  options: readonly { value: string; label: string }[]
}) {
  const id = useId()
  return (
    <div className="mb-3">
      <label htmlFor={id} className="mb-1 block text-sm font-medium text-neutral-900">
        {label}
      </label>
      <select
        id={id}
        className="block min-h-10 w-full max-w-md rounded-md border border-neutral-500 bg-white px-3 py-2 text-neutral-950"
        {...select}
      >
        {options.map((option) => (
          <option key={option.value} value={option.value}>
            {option.label}
          </option>
        ))}
      </select>
    </div>
  )
}

const badgeTone: Record<string, string> = {
  active: 'bg-green-100 text-green-900',
  verified: 'bg-green-100 text-green-900',
  transferred: 'bg-green-100 text-green-900',
  rejected: 'bg-neutral-200 text-neutral-900',
  suspended: 'bg-red-100 text-red-900',
  open: 'bg-amber-100 text-amber-950',
  override: 'bg-amber-100 text-amber-950',
  full: 'bg-green-100 text-green-900',
  partial: 'bg-amber-100 text-amber-950',
  none: 'bg-neutral-200 text-neutral-900',
}

export function Badge({ children }: { children: string }) {
  const tone = badgeTone[children] ?? 'bg-neutral-200 text-neutral-900'
  return (
    <span className={`inline-block rounded px-2 py-0.5 text-xs font-semibold ${tone}`}>
      {children}
    </span>
  )
}

export function Notice({
  tone = 'info',
  children,
  title,
}: {
  tone?: 'info' | 'error' | 'success'
  children: ReactNode
  title?: string
}) {
  const style = {
    info: 'border-blue-300 bg-blue-50 text-blue-950',
    error: 'border-red-300 bg-red-50 text-red-950',
    success: 'border-green-300 bg-green-50 text-green-950',
  }[tone]
  return (
    <div
      role={tone === 'error' ? 'alert' : 'status'}
      className={`mb-4 rounded-md border p-3 text-sm ${style}`}
    >
      {title ? <p className="font-semibold">{title}</p> : null}
      <div>{children}</div>
    </div>
  )
}

/** Explains a failed call in words. */
export function ErrorNote({ error }: { error: unknown }) {
  if (!error) return null
  const detail = error instanceof ApiError ? error.message : 'Something went wrong.'
  const id = error instanceof ApiError && error.requestId ? ` (request ${error.requestId})` : ''
  return (
    <Notice tone="error" title="The request failed">
      {detail}
      {id}
    </Notice>
  )
}

export function NotAvailable({ title, children }: { title: string; children: ReactNode }) {
  return (
    <Notice title={`${title} is not available yet`}>
      <p>{children}</p>
    </Notice>
  )
}

export interface Column<Row> {
  header: string
  cell: (row: Row) => ReactNode
}

export function DataTable<Row>({
  caption,
  columns,
  rows,
  rowKey,
  empty = 'Nothing here yet.',
}: {
  caption: string
  columns: readonly Column<Row>[]
  rows: readonly Row[]
  rowKey: (row: Row) => string
  empty?: string
}) {
  if (rows.length === 0) return <p className="text-neutral-700">{empty}</p>
  return (
    <div className="overflow-x-auto">
      <table className="w-full border-collapse text-left text-sm">
        <caption className="sr-only">{caption}</caption>
        <thead>
          <tr className="border-b border-neutral-400">
            {columns.map((column) => (
              <th
                key={column.header}
                scope="col"
                className="px-3 py-2 font-semibold text-neutral-900"
              >
                {column.header}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map((row) => (
            <tr key={rowKey(row)} className="border-b border-neutral-200 align-top">
              {columns.map((column) => (
                <td key={column.header} className="px-3 py-2 text-neutral-900">
                  {column.cell(row)}
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}

export function Loading<T>({
  resource,
  children,
}: {
  resource: Resource<T>
  children: (data: T) => ReactNode
}) {
  if (resource.error) return <ErrorNote error={resource.error} />
  if (resource.data === undefined) return <p role="status">Loading…</p>
  return <>{children(resource.data)}</>
}

/** Runs an action and shows its failure; the caller decides what success does. */
export function useAction() {
  const [error, setError] = useState<unknown>()
  const [busy, setBusy] = useState(false)
  async function run(action: () => Promise<void>): Promise<boolean> {
    setBusy(true)
    setError(undefined)
    try {
      await action()
      return true
    } catch (failure) {
      setError(failure)
      return false
    } finally {
      setBusy(false)
    }
  }
  return { error, busy, run }
}
