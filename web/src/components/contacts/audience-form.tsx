'use client'

import { useState } from 'react'
import { TextAreaField } from '@/components/form-controls'
import { Button, Card, ErrorNote, Field, Notice, SelectField, useAction } from '@/components/ui'
import { patch, post } from '@/lib/api'
import type { Audience, AudiencePreview } from '@/lib/content-types'
import { parseJsonObject } from '@/lib/json-object'
import { type Combinator, fromFilter, toFilter } from '@/lib/segment'
import { type KeyedCondition, SegmentBuilder, keyedCondition } from './segment-builder'

export function PreviewResult({ preview }: { preview: AudiencePreview }) {
  return (
    <Notice title={`${String(preview.count)} matching contacts`}>
      {preview.sample.length > 0 ? (
        <>
          <p>Sample:</p>
          <ul className="list-disc pl-5">
            {preview.sample.map((contact) => (
              <li key={contact.id}>{contact.email}</li>
            ))}
          </ul>
        </>
      ) : (
        <p>Nobody matches yet.</p>
      )}
    </Notice>
  )
}

export function AudienceForm({
  audience,
  onSaved,
  onClose,
}: {
  audience?: Audience
  onSaved: () => void
  onClose: () => void
}) {
  const [initial] = useState(() =>
    audience?.filter ? fromFilter(audience.filter) : { combinator: 'and' as const, conditions: [] },
  )
  const [name, setName] = useState(audience?.name ?? '')
  const [kind, setKind] = useState(audience?.kind ?? 'static')
  const [combinator, setCombinator] = useState<Combinator>(initial?.combinator ?? 'and')
  const [conditions, setConditions] = useState<KeyedCondition[]>(() =>
    initial && initial.conditions.length > 0
      ? initial.conditions.map(keyedCondition)
      : [keyedCondition()],
  )
  // A filter the builder cannot show is edited as it is.
  const [json, setJson] = useState(() => (initial ? '' : JSON.stringify(audience?.filter, null, 2)))
  const [preview, setPreview] = useState<AudiencePreview>()
  const action = useAction()
  const filter = () =>
    initial ? toFilter(combinator, conditions) : parseJsonObject(json, 'The filter')
  return (
    <Card title={audience ? `Edit audience ${audience.name}` : 'New audience'}>
      <form
        onSubmit={(event) => {
          event.preventDefault()
          void action
            .run(async () => {
              const body = {
                name,
                kind,
                ...(kind === 'segment' ? { filter: filter() } : {}),
              }
              if (audience) await patch(`/v1/audiences/${audience.id}`, body)
              else await post('/v1/audiences', body)
            })
            .then((ok) => {
              if (ok) onSaved()
            })
        }}
      >
        <ErrorNote error={action.error} />
        <Field
          label="Audience name"
          value={name}
          required
          onChange={(e) => {
            setName(e.target.value)
          }}
        />
        {audience ? null : (
          <SelectField
            label="Kind"
            value={kind}
            onChange={(e) => {
              setKind(e.target.value)
            }}
            options={[
              { value: 'static', label: 'Static: you choose the members' },
              { value: 'segment', label: 'Segment: a filter chooses them' },
            ]}
          />
        )}
        {kind === 'segment' ? (
          <>
            {initial ? (
              <SegmentBuilder
                combinator={combinator}
                conditions={conditions}
                onCombinator={setCombinator}
                onChange={setConditions}
              />
            ) : (
              <TextAreaField
                label="Filter (JSON)"
                rows={10}
                value={json}
                onChange={(e) => {
                  setJson(e.target.value)
                }}
              />
            )}
            {preview ? <PreviewResult preview={preview} /> : null}
          </>
        ) : null}
        <div className="flex flex-wrap gap-2">
          {kind === 'segment' ? (
            <Button
              disabled={action.busy}
              onClick={() =>
                void action.run(async () => {
                  setPreview(undefined)
                  setPreview(
                    await post<AudiencePreview>(
                      '/v1/audiences/preview',
                      { filter: filter() },
                      false,
                    ),
                  )
                })
              }
            >
              Preview matches
            </Button>
          ) : null}
          <Button type="submit" tone="primary" disabled={action.busy}>
            Save audience
          </Button>
          <Button onClick={onClose}>Close</Button>
        </div>
      </form>
    </Card>
  )
}
