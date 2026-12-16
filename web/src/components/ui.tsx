'use client'

import Link from 'next/link'
import { type ComponentProps, type ReactNode, useId, useState } from 'react'
import { ApiError, isSessionNotAccepted } from '@/lib/api'
import type { PagedList, Resource } from '@/lib/use-resource'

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

export function LinkButton({
  href,
  children,
  tone = 'secondary',
}: {
  href: string
  children: ReactNode
  tone?: keyof typeof buttonTone
}) {
  return (
    <Link href={href} className={`${buttonBase} ${buttonTone[tone]}`}>
      {children}
    </Link>
  )
}

export function ExternalLink({ href, children }: { href: string; children: ReactNode }) {
  return (
    <a
      href={href}
      className="font-medium text-blue-800 underline"
      rel="noopener noreferrer"
      target="_blank"
    >
      {children}
      <span className="sr-only"> (opens in a new tab)</span>
    </a>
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
  return (
    <section className="mb-6 rounded-lg border border-neutral-300 bg-white p-5">
      {title || actions ? (
        <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
          {title ? <h2 className="text-lg font-semibold text-neutral-950">{title}</h2> : <span />}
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
  subscribed: 'bg-green-100 text-green-900',
  delivered: 'bg-green-100 text-green-900',
  completed: 'bg-green-100 text-green-900',
  closed: 'bg-green-100 text-green-900',
  pending: 'bg-amber-100 text-amber-950',
  scheduled: 'bg-amber-100 text-amber-950',
  retrying: 'bg-amber-100 text-amber-950',
  draft: 'bg-neutral-200 text-neutral-900',
  failed: 'bg-red-100 text-red-900',
  suspended: 'bg-red-100 text-red-900',
  dlq: 'bg-red-100 text-red-900',
  open: 'bg-red-100 text-red-900',
  revoked: 'bg-neutral-200 text-neutral-900',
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

/** Explains a failed call in words; a `/v1` 401 is the known session gap, not a sign-out. */
export function ErrorNote({ error }: { error: unknown }) {
  if (!error) return null
  if (isSessionNotAccepted(error)) {
    return (
      <Notice tone="info" title="The API does not accept console sessions here yet">
        This page reads the organization API (<code>/v1</code>), which accepts API keys only. A
        session-authenticated route for the console is the missing piece, so this data cannot be
        shown yet. Nothing is wrong with your sign-in.
      </Notice>
    )
  }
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

/** A list resource with its loading, error and empty states and "load more". */
export function ListView<Row>({
  list,
  caption,
  columns,
  rowKey,
  empty,
}: {
  list: PagedList<Row>
  caption: string
  columns: readonly Column<Row>[]
  rowKey: (row: Row) => string
  empty?: string
}) {
  return (
    <>
      <ErrorNote error={list.error} />
      {list.data ? (
        <DataTable
          caption={caption}
          columns={columns}
          rows={list.data}
          rowKey={rowKey}
          empty={empty}
        />
      ) : list.error ? null : (
        <p role="status">Loading…</p>
      )}
      {list.hasMore ? (
        <div className="mt-3">
          <Button onClick={list.loadMore} disabled={list.loading}>
            Load more
          </Button>
        </div>
      ) : null}
    </>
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

/** A secret shown exactly once (API key, signing secret, app password). */
export function SecretOnce({
  label,
  secret,
  onDone,
}: {
  label: string
  secret: string
  onDone: () => void
}) {
  return (
    <Notice tone="success" title={`${label}: copy it now, it is shown only once`}>
      <code className="block rounded bg-white p-2 font-mono break-all text-neutral-950">
        {secret}
      </code>
      <div className="mt-2">
        <Button onClick={onDone}>I have saved it</Button>
      </div>
    </Notice>
  )
}
