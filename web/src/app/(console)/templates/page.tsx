'use client'

import { useState } from 'react'
import { MessageFrame } from '@/components/message-frame'
import { Badge, Button, Card, ErrorNote, ListView, Loading, PageHeader } from '@/components/ui'
import { post } from '@/lib/api'
import type { Template, TemplatePreview } from '@/lib/types'
import { useResource, usePagedList } from '@/lib/use-resource'

function Preview({ template }: { template: Template }) {
  const preview = useResource<TemplatePreview>(`preview:${template.id}`, () =>
    post<TemplatePreview>(`/v1/templates/${template.id}/preview`, { variables: {} }),
  )
  return (
    <Card title={`Preview of ${template.name}`}>
      <Loading resource={preview}>
        {(data) => (
          <>
            <p className="mb-2">
              <strong>Subject:</strong> {data.subject ?? ''}
            </p>
            {data.missing_variables && data.missing_variables.length > 0 ? (
              <p className="mb-2 text-sm text-neutral-700">
                Placeholders shown for missing variables: {data.missing_variables.join(', ')}.
              </p>
            ) : null}
            {data.html ? (
              <MessageFrame html={data.html} title={`Rendered ${template.name}`} />
            ) : (
              <pre className="whitespace-pre-wrap">{data.text}</pre>
            )}
          </>
        )}
      </Loading>
    </Card>
  )
}

export default function TemplatesPage() {
  const list = usePagedList<Template>('/v1/templates')
  const [selected, setSelected] = useState<Template>()
  return (
    <>
      <PageHeader
        title="Templates"
        lead="Stored MJML and HTML templates with numbered versions. The visual editor is not built yet; create and publish versions with the API, SDK or concordctl."
      />
      <Card title="Templates">
        <ListView
          list={list}
          caption="Templates"
          rowKey={(t) => t.id}
          empty="No templates yet."
          columns={[
            { header: 'Name', cell: (t) => t.name },
            { header: 'Slug', cell: (t) => <code>{t.slug}</code> },
            { header: 'Stream', cell: (t) => t.stream },
            {
              header: 'Published',
              cell: (t) =>
                t.active_version > 0 ? (
                  <Badge>{`version ${String(t.active_version)}`}</Badge>
                ) : (
                  'not published'
                ),
            },
            {
              header: 'Actions',
              cell: (t) => (
                <Button
                  onClick={() => {
                    setSelected(t)
                  }}
                >
                  Preview<span className="sr-only"> {t.name}</span>
                </Button>
              ),
            },
          ]}
        />
      </Card>
      {selected ? (
        <Preview key={selected.id} template={selected} />
      ) : (
        <ErrorNote error={undefined} />
      )}
    </>
  )
}
