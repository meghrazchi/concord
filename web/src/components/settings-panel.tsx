'use client'

import { useState } from 'react'
import { api, get } from '@/lib/api'
import { formatValue } from '@/lib/format'
import type { Setting } from '@/lib/types'
import { type Page } from '@/lib/api'
import { useResource } from '@/lib/use-resource'
import { Badge, Button, Card, ErrorNote, Field, Loading, Notice, useAction } from './ui'

function rangeText(setting: Setting): string {
  const { range } = setting
  if (!range) return 'any value'
  if (range.allowed && range.allowed.length > 0)
    return `one of ${range.allowed.map(formatValue).join(', ')}`
  if (range.min !== undefined || range.max !== undefined) {
    return `${formatValue(range.min ?? 'no minimum')} to ${formatValue(range.max ?? 'no maximum')}`
  }
  return 'any value'
}

function sourceText(setting: Setting): string {
  switch (setting.source) {
    case 'override':
      return 'Set by Concord staff (read-only)'
    case 'organization':
      return 'Set by your organization'
    case 'plan':
      return setting.plan ? `From the ${setting.plan} plan` : 'From your plan'
    case 'default':
      return 'Platform default'
    default:
      return setting.source
  }
}

function parseValue(type: string, text: string): unknown {
  if (type === 'bool' || type === 'boolean') return text === 'true'
  if (type === 'int' || type === 'integer' || type === 'number') return Number(text)
  return text
}

function SettingRow({
  setting,
  canWrite,
  onSaved,
}: {
  setting: Setting
  canWrite: boolean
  onSaved: () => void
}) {
  const [draft, setDraft] = useState(formatValue(setting.value))
  const action = useAction()
  const editable = setting.editable && canWrite && !setting.sensitive
  const save = (value: unknown) =>
    action
      .run(async () => {
        await api('PATCH', `/v1/settings/${encodeURIComponent(setting.key)}`, { body: { value } })
      })
      .then((ok) => {
        if (ok) onSaved()
      })
  return (
    <li className="border-b border-neutral-200 py-3">
      <p className="font-mono text-sm font-semibold">{setting.key}</p>
      <p className="text-sm text-neutral-700">{setting.description}</p>
      <p className="mt-1 text-sm">
        Value: <strong>{setting.sensitive ? 'hidden' : formatValue(setting.value)}</strong> ·{' '}
        {sourceText(setting)} · allowed: {rangeText(setting)}{' '}
        {setting.editable ? null : <Badge>read-only</Badge>}
      </p>
      <ErrorNote error={action.error} />
      {editable ? (
        <form
          className="mt-2 flex flex-wrap items-end gap-2"
          onSubmit={(event) => {
            event.preventDefault()
            void save(parseValue(setting.type, draft))
          }}
        >
          <Field
            label={`New value for ${setting.key}`}
            value={draft}
            onChange={(e) => {
              setDraft(e.target.value)
            }}
          />
          <div className="mb-3 flex gap-2">
            <Button type="submit" tone="primary" disabled={action.busy}>
              Save
            </Button>
            {setting.source === 'organization' ? (
              <Button disabled={action.busy} onClick={() => void save(null)}>
                Reset to {setting.plan ? 'plan' : 'default'}
              </Button>
            ) : null}
          </div>
        </form>
      ) : null}
    </li>
  )
}

/** Settings of one category, rendered from the catalog: a new setting needs no UI work. */
export function SettingsPanel({
  categoryPrefix,
  title,
  canWrite,
  exclude = [],
}: {
  categoryPrefix: string
  title: string
  canWrite: boolean
  /** Keys that have their own controls on the page. */
  exclude?: readonly string[]
}) {
  const resource = useResource<Setting[]>(`settings:${categoryPrefix}`, async (signal) => {
    const page = await get<Page<Setting>>('/v1/settings', { limit: 100 }, signal)
    return page.data.filter(
      (s) =>
        !exclude.includes(s.key) &&
        (s.key.startsWith(categoryPrefix) || s.category === categoryPrefix),
    )
  })
  return (
    <Card title={title}>
      <Loading resource={resource}>
        {(settings) =>
          settings.length === 0 ? (
            <Notice>
              The catalog has no settings for this area that your organization can see.
            </Notice>
          ) : (
            <ul>
              {settings.map((setting) => (
                <SettingRow
                  key={setting.key}
                  setting={setting}
                  canWrite={canWrite}
                  onSaved={resource.reload}
                />
              ))}
            </ul>
          )
        }
      </Loading>
    </Card>
  )
}
