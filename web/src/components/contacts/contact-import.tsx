'use client'

import { useId, useState } from 'react'
import { Button, Card, ErrorNote, Notice, SelectField, useAction } from '@/components/ui'
import { api, get, userError } from '@/lib/api'
import type { ImportJob } from '@/lib/content-types'

/** The import file limit of the API (docs/API.md, contacts:import). */
export const maxImportBytes = 8 * 1024 * 1024

const isRunning = (job: ImportJob) => job.status === 'queued' || job.status === 'running'

export function ContactImport({ onImported }: { onImported: () => void }) {
  const fileId = useId()
  const [file, setFile] = useState<File>()
  const [provenance, setProvenance] = useState('unknown')
  const [job, setJob] = useState<ImportJob>()
  const action = useAction()
  const show = (next: ImportJob) => {
    setJob(next)
    if (!isRunning(next)) onImported()
  }
  return (
    <Card title="Import from CSV">
      <form
        onSubmit={(event) => {
          event.preventDefault()
          void action.run(async () => {
            if (!file) throw userError('Choose a CSV file.')
            if (file.size > maxImportBytes) throw userError('The file is larger than 8 MiB.')
            setJob(undefined)
            show(
              await api<ImportJob>('POST', '/v1/contacts:import', {
                file: { content: file, type: 'text/csv' },
                query: { provenance },
                idempotent: true,
              }),
            )
          })
        }}
      >
        <ErrorNote error={action.error} />
        <div className="mb-3">
          <label htmlFor={fileId} className="mb-1 block text-sm font-medium">
            CSV file
          </label>
          <input
            id={fileId}
            type="file"
            accept=".csv,text/csv"
            aria-describedby={`${fileId}-hint`}
            onChange={(e) => {
              setFile(e.target.files?.[0])
            }}
          />
          <p id={`${fileId}-hint`} className="mt-1 text-sm text-neutral-700">
            Columns email, consent_source and consent_at; consent_ip and timezone are optional,
            other columns become attributes.
          </p>
        </div>
        <SelectField
          label="Consent of these rows"
          value={provenance}
          onChange={(e) => {
            setProvenance(e.target.value)
          }}
          options={[
            { value: 'unknown', label: 'Unknown: new contacts stay pending' },
            { value: 'known', label: 'Known: new contacts are subscribed' },
          ]}
        />
        <Button type="submit" tone="primary" disabled={action.busy}>
          Import contacts
        </Button>
      </form>
      {job ? (
        <div className="mt-4">
          <Notice title={`Import ${job.status}`}>
            <p>
              {job.total_rows} rows: {job.created} created, {job.updated} updated, {job.duplicates}{' '}
              duplicates, {job.invalid} invalid, {job.suppressed} suppressed.
            </p>
            {job.failure_code ? <p>Failure: {job.failure_code}</p> : null}
            {job.errors.length > 0 ? (
              <ul className="list-disc pl-5">
                {job.errors.map((e) => (
                  <li key={`${String(e.row)}-${e.code}`}>
                    Row {e.row}: {e.code} {e.field}
                  </li>
                ))}
              </ul>
            ) : null}
          </Notice>
          {isRunning(job) ? (
            <Button
              disabled={action.busy}
              onClick={() =>
                void action.run(async () => {
                  show(await get<ImportJob>(`/v1/contacts/imports/${job.id}`))
                })
              }
            >
              Check progress
            </Button>
          ) : null}
        </div>
      ) : null}
    </Card>
  )
}
