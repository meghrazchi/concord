'use client'

import { Suspense, lazy, useState } from 'react'
import { ConfirmButton } from '@/components/form-controls'
import { MessageFrame } from '@/components/message-frame'
import {
  Badge,
  Button,
  Card,
  ErrorNote,
  ListView,
  Loading,
  PageHeader,
  useAction,
} from '@/components/ui'
import { del, get, post } from '@/lib/api'
import type { TemplateDetail } from '@/lib/content-types'
import { useAccess } from '@/lib/session'
import type { Template, TemplatePreview } from '@/lib/types'
import { useResource, usePagedList } from '@/lib/use-resource'

// The editor and the version history load only when somebody opens them.
const TemplateEditor = lazy(async () => ({
  default: (await import('@/components/templates/template-editor')).TemplateEditor,
}))
const TemplateVersions = lazy(async () => ({
  default: (await import('@/components/templates/template-versions')).TemplateVersions,
}))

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

type Open =
  | { view: 'preview'; template: Template }
  | { view: 'versions'; template: Template }
  | { view: 'new' }
  | { view: 'edit'; detail: TemplateDetail }

export default function TemplatesPage() {
  const canWrite = useAccess('templates') === 'write'
  const list = usePagedList<Template>('/v1/templates')
  const [open, setOpen] = useState<Open>()
  // A new number starts a fresh editor; saving keeps the one on screen.
  const [editorKey, setEditorKey] = useState(0)
  const action = useAction()
  const edit = (id: string, version?: number) =>
    action.run(async () => {
      const detail = await get<TemplateDetail>(`/v1/templates/${id}`, { version })
      setEditorKey((key) => key + 1)
      setOpen({ view: 'edit', detail })
    })
  return (
    <>
      <PageHeader
        title="Templates"
        lead="MJML and HTML templates with numbered versions. Only the published version is sent."
      >
        {canWrite ? (
          <Button
            tone="primary"
            onClick={() => {
              setEditorKey((key) => key + 1)
              setOpen({ view: 'new' })
            }}
          >
            New template
          </Button>
        ) : null}
      </PageHeader>
      <Card title="Templates">
        <ErrorNote error={action.error} />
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
                <span className="flex flex-wrap gap-2">
                  <Button
                    onClick={() => {
                      setOpen({ view: 'preview', template: t })
                    }}
                  >
                    Preview<span className="sr-only"> {t.name}</span>
                  </Button>
                  <Button
                    onClick={() => {
                      setOpen({ view: 'versions', template: t })
                    }}
                  >
                    Versions<span className="sr-only"> of {t.name}</span>
                  </Button>
                  {canWrite ? (
                    <>
                      <Button disabled={action.busy} onClick={() => void edit(t.id)}>
                        Edit<span className="sr-only"> {t.name}</span>
                      </Button>
                      <ConfirmButton
                        label="Delete"
                        subject={t.name}
                        disabled={action.busy}
                        onConfirm={() =>
                          void action.run(async () => {
                            await del(`/v1/templates/${t.id}`)
                            setOpen(undefined)
                            list.reload()
                          })
                        }
                      />
                    </>
                  ) : null}
                </span>
              ),
            },
          ]}
        />
      </Card>
      <Suspense fallback={<p role="status">Loading…</p>}>
        {open?.view === 'preview' ? (
          <Preview key={open.template.id} template={open.template} />
        ) : null}
        {open?.view === 'versions' ? (
          <TemplateVersions
            key={open.template.id}
            template={open.template}
            canWrite={canWrite}
            onOpen={(version) => void edit(open.template.id, version)}
            onPublished={(template) => {
              setOpen({ view: 'versions', template })
              list.reload()
            }}
          />
        ) : null}
        {open?.view === 'new' || open?.view === 'edit' ? (
          <TemplateEditor
            key={editorKey}
            detail={open.view === 'edit' ? open.detail : undefined}
            onSaved={() => {
              list.reload()
            }}
            onClose={() => {
              setOpen(undefined)
            }}
          />
        ) : null}
      </Suspense>
    </>
  )
}
