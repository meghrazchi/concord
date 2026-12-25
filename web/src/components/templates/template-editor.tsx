'use client'

import { useState } from 'react'
import { TextAreaField } from '@/components/form-controls'
import { Button, Card, ErrorNote, Field, Notice, SelectField, useAction } from '@/components/ui'
import { post } from '@/lib/api'
import { fromMjml, newBlock, toMjml } from '@/lib/blocks'
import type { TemplateCheck, TemplateDetail, TemplateVersion } from '@/lib/content-types'
import { parseJsonObject } from '@/lib/json-object'
import { BlockEditor, type KeyedBlock, keyed } from './block-editor'
import { CheckResult } from './check-result'

type Mode = 'blocks' | 'mjml' | 'html'

const modes = [
  { value: 'blocks', label: 'Blocks (builds MJML)' },
  { value: 'mjml', label: 'MJML source' },
  { value: 'html', label: 'HTML source' },
]

function initialDraft(version: TemplateVersion | null | undefined) {
  if (!version) {
    return {
      mode: 'blocks' as Mode,
      source: '',
      blocks: [keyed(newBlock('heading')), keyed(newBlock('text'))],
    }
  }
  if (version.mjml) {
    const blocks = fromMjml(version.mjml)
    return blocks
      ? { mode: 'blocks' as Mode, source: version.mjml, blocks: blocks.map(keyed) }
      : { mode: 'mjml' as Mode, source: version.mjml, blocks: [] as KeyedBlock[] }
  }
  return { mode: 'html' as Mode, source: version.html ?? '', blocks: [] as KeyedBlock[] }
}

/** Writes a new version of a template; an existing version never changes. */
export function TemplateEditor({
  detail,
  onSaved,
  onClose,
}: {
  /** The version to start from, or nothing for a new template. */
  detail?: TemplateDetail
  onSaved: (saved: TemplateDetail) => void
  onClose: () => void
}) {
  const version = detail?.version
  const [initial] = useState(() => initialDraft(version))
  const [slug, setSlug] = useState(detail?.template.slug ?? '')
  const [name, setName] = useState(detail?.template.name ?? '')
  const [stream, setStream] = useState(detail?.template.stream ?? 'transactional')
  const [subject, setSubject] = useState(version?.subject ?? '')
  const [mode, setMode] = useState<Mode>(initial.mode)
  const [source, setSource] = useState(initial.source)
  const [blocks, setBlocks] = useState<KeyedBlock[]>(initial.blocks)
  const [plainText, setPlainText] = useState(version?.text ?? '')
  const [variables, setVariables] = useState('')
  const [check, setCheck] = useState<TemplateCheck>()
  const [saved, setSaved] = useState('')
  const [unreadable, setUnreadable] = useState(false)
  const action = useAction()

  const body = () => (mode === 'blocks' ? toMjml(blocks) : source)
  const content = () => ({
    subject,
    stream,
    text: plainText,
    ...(mode === 'html' ? { html: body() } : { mjml: body() }),
  })
  const changeMode = (next: Mode) => {
    setUnreadable(false)
    if (next === 'blocks') {
      const read = fromMjml(source)
      // Source the editor cannot read is replaced only when it is empty.
      if (read) setBlocks(read.map(keyed))
      else if (source.trim() !== '') {
        setUnreadable(true)
        return
      }
    } else if (mode === 'blocks') {
      setSource(next === 'mjml' ? toMjml(blocks) : '')
    }
    setMode(next)
  }
  const validate = () =>
    action.run(async () => {
      setCheck(undefined)
      setCheck(
        await post<TemplateCheck>(
          '/v1/templates/validate',
          { ...content(), variables: parseJsonObject(variables, 'Sample variables') },
          false,
        ),
      )
    })
  const save = (publish: boolean) =>
    action.run(async () => {
      setSaved('')
      const result = await post<TemplateDetail>('/v1/templates', {
        ...content(),
        slug,
        name,
        publish,
      })
      const number = String(result.version?.number ?? '')
      setSaved(
        publish ? `Version ${number} saved and published.` : `Version ${number} saved as a draft.`,
      )
      onSaved(result)
    })

  return (
    <>
      <Card title={detail ? `Edit ${detail.template.name}` : 'New template'}>
        <form
          onSubmit={(event) => {
            event.preventDefault()
            void save(false)
          }}
        >
          <Field
            label="Slug"
            value={slug}
            onChange={(e) => {
              setSlug(e.target.value)
            }}
            readOnly={detail !== undefined}
            maxLength={64}
            required
            hint="The stable name a send uses."
          />
          <Field
            label="Template name"
            value={name}
            onChange={(e) => {
              setName(e.target.value)
            }}
            maxLength={200}
            required
          />
          <SelectField
            label="Stream"
            value={stream}
            onChange={(e) => {
              setStream(e.target.value)
            }}
            options={[
              { value: 'transactional', label: 'Transactional' },
              { value: 'marketing', label: 'Marketing' },
            ]}
          />
          <Field
            label="Subject"
            value={subject}
            onChange={(e) => {
              setSubject(e.target.value)
            }}
            maxLength={998}
            required
          />
          <SelectField
            label="Editor"
            value={mode}
            onChange={(e) => {
              changeMode(e.target.value as Mode)
            }}
            options={modes}
          />
          {unreadable ? (
            <Notice>
              The block editor cannot open this source. Clear it to start with blocks.
            </Notice>
          ) : null}
          {mode === 'blocks' ? (
            <BlockEditor blocks={blocks} onChange={setBlocks} />
          ) : (
            <TextAreaField
              label={mode === 'mjml' ? 'MJML source' : 'HTML source'}
              rows={16}
              spellCheck={false}
              value={source}
              onChange={(e) => {
                setSource(e.target.value)
              }}
              required
              hint={
                mode === 'mjml'
                  ? 'The block editor opens only MJML that it wrote itself.'
                  : undefined
              }
            />
          )}
          <TextAreaField
            label="Plain text (optional)"
            value={plainText}
            onChange={(e) => {
              setPlainText(e.target.value)
            }}
            hint="Generated from the HTML when left empty."
          />
          <TextAreaField
            label="Sample variables (JSON)"
            value={variables}
            onChange={(e) => {
              setVariables(e.target.value)
            }}
            hint="Used only to validate and preview."
          />
          <ErrorNote error={action.error} />
          {saved ? <Notice tone="success">{saved}</Notice> : null}
          <div className="flex flex-wrap gap-2">
            <Button disabled={action.busy} onClick={() => void validate()}>
              Validate and preview
            </Button>
            <Button type="submit" disabled={action.busy}>
              Save draft
            </Button>
            <Button
              tone="primary"
              disabled={action.busy}
              onClick={(event) => {
                if (event.currentTarget.form?.reportValidity()) void save(true)
              }}
            >
              Save and publish
            </Button>
            <Button onClick={onClose}>Close editor</Button>
          </div>
        </form>
      </Card>
      {check ? <CheckResult title="Validation preview" check={check} /> : null}
    </>
  )
}
