'use client'

import { useEffect } from 'react'
import { Badge, Button, ErrorNote, ListView, useAction } from '@/components/ui'
import { download, post } from '@/lib/api'
import { formatBytes, formatDateTime } from '@/lib/format'
import type { PrivacyExport } from '@/lib/types'
import { usePagedList } from '@/lib/use-resource'

const pollMillis = 5000

async function saveArchive(id: string): Promise<void> {
  const url = URL.createObjectURL(await download(`/v1/privacy/exports/${id}/download`))
  const link = document.createElement('a')
  link.href = url
  link.download = `${id}.zip`
  link.click()
  URL.revokeObjectURL(url)
}

/** Requests an export of the organization or of the signed-in user and lists them. */
export function DataExport({ subject }: { subject: PrivacyExport['subject'] }) {
  const list = usePagedList<PrivacyExport>('/v1/privacy/exports')
  const action = useAction()
  const rows = list.data?.filter((row) => row.subject === subject)
  const waiting = rows?.some((row) => row.status === 'pending') ?? false
  const { reload } = list
  useEffect(() => {
    if (!waiting) return
    const timer = setInterval(reload, pollMillis)
    return () => {
      clearInterval(timer)
    }
  }, [waiting, reload])
  return (
    <>
      <ErrorNote error={action.error} />
      <div className="mb-3">
        <Button
          tone="primary"
          disabled={action.busy || waiting}
          onClick={() => {
            void action
              .run(async () => {
                await post('/v1/privacy/exports', { subject })
              })
              .then((ok) => {
                if (ok) reload()
              })
          }}
        >
          Request export
        </Button>
      </div>
      <ListView
        list={{ ...list, data: rows }}
        caption="Data exports"
        rowKey={(row) => row.id}
        empty="No exports yet."
        columns={[
          { header: 'Requested', cell: (row) => formatDateTime(row.created_at) },
          { header: 'Status', cell: (row) => <Badge>{row.status}</Badge> },
          {
            header: 'Archive',
            cell: (row) =>
              row.status === 'completed' ? (
                <>
                  <Button
                    disabled={action.busy}
                    onClick={() => {
                      void action.run(() => saveArchive(row.id))
                    }}
                  >
                    Download ({formatBytes(row.size_bytes)})
                  </Button>
                  <p className="mt-1">Deleted {formatDateTime(row.expires_at)}</p>
                </>
              ) : (
                (row.failure_code ?? '')
              ),
          },
        ]}
      />
    </>
  )
}
