'use client'

import { useState } from 'react'
import { Badge, Button, Card, ErrorNote, ListView, useAction } from '@/components/ui'
import { post } from '@/lib/api'
import type { TemplateCheck, TemplateVersion } from '@/lib/content-types'
import { formatDateTime } from '@/lib/format'
import type { Template } from '@/lib/types'
import { usePagedList } from '@/lib/use-resource'
import { CheckResult } from './check-result'

export function TemplateVersions({
  template,
  canWrite,
  onOpen,
  onPublished,
}: {
  template: Template
  canWrite: boolean
  onOpen: (version: number) => void
  onPublished: (template: Template) => void
}) {
  const list = usePagedList<TemplateVersion>(`/v1/templates/${template.id}/versions`)
  const [preview, setPreview] = useState<{ number: number; check: TemplateCheck }>()
  const action = useAction()
  return (
    <>
      <Card title={`Versions of ${template.name}`}>
        <ErrorNote error={action.error} />
        <ListView
          list={list}
          caption="Template versions"
          rowKey={(v) => v.id}
          columns={[
            { header: 'Version', cell: (v) => v.number },
            { header: 'Subject', cell: (v) => v.subject },
            { header: 'Saved', cell: (v) => formatDateTime(v.created_at) },
            {
              header: 'State',
              cell: (v) =>
                v.number === template.active_version ? <Badge>active</Badge> : 'not published',
            },
            {
              header: 'Actions',
              cell: (v) => (
                <span className="flex flex-wrap gap-2">
                  <Button
                    disabled={action.busy}
                    onClick={() =>
                      void action.run(async () => {
                        const check = await post<TemplateCheck>(
                          `/v1/templates/${template.id}/preview`,
                          { version: v.number, variables: {} },
                          false,
                        )
                        setPreview({ number: v.number, check })
                      })
                    }
                  >
                    Preview<span className="sr-only"> version {v.number}</span>
                  </Button>
                  {canWrite ? (
                    <Button
                      onClick={() => {
                        onOpen(v.number)
                      }}
                    >
                      Edit<span className="sr-only"> version {v.number}</span>
                    </Button>
                  ) : null}
                  {canWrite && v.number !== template.active_version ? (
                    <Button
                      disabled={action.busy}
                      onClick={() =>
                        void action.run(async () => {
                          const published = await post<{ template: Template }>(
                            `/v1/templates/${template.id}/versions/${String(v.number)}/publish`,
                          )
                          onPublished(published.template)
                        })
                      }
                    >
                      Publish<span className="sr-only"> version {v.number}</span>
                    </Button>
                  ) : null}
                </span>
              ),
            },
          ]}
        />
      </Card>
      {preview ? (
        <CheckResult
          key={preview.number}
          title={`Preview of version ${String(preview.number)}`}
          check={preview.check}
        />
      ) : null}
    </>
  )
}
