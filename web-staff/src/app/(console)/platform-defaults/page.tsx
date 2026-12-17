'use client'

import { useState } from 'react'
import { ChangeForm } from '@/components/change-form'
import { Card, Field, NotAvailable, Notice, PageHeader, SelectField } from '@/components/ui'
import { put } from '@/lib/api'
import { formatValue } from '@/lib/format'
import { type PlatformValueKind, parsePlatformValue, settingKeyPattern } from '@/lib/settings'
import { useSession } from '@/lib/session'
import type { PlatformSettingResult } from '@/lib/types'

const kinds: { value: PlatformValueKind; label: string }[] = [
  { value: 'number', label: 'A number' },
  { value: 'boolean', label: 'true or false' },
  { value: 'text', label: 'Text' },
  { value: 'remove', label: 'Remove the platform value (back to the catalog default)' },
]

export default function PlatformDefaultsPage() {
  const { can } = useSession()
  const [key, setKey] = useState('')
  const [kind, setKind] = useState<PlatformValueKind>('number')
  const [text, setText] = useState('')
  const [result, setResult] = useState<PlatformSettingResult>()
  return (
    <>
      <PageHeader
        title="Platform defaults"
        lead="The platform values of the settings catalog. They apply to every organization that has no value of its own."
      />
      <NotAvailable title="The list of platform values">
        The core has no operation to read platform values, so they cannot be listed here. The result
        of a change shows the value now in force.
      </NotAvailable>
      {can('admin:platform_settings.write') ? (
        <Card title="Set a platform value">
          <ChangeForm
            fields={
              <>
                <Field
                  label="Setting key"
                  value={key}
                  autoComplete="off"
                  spellCheck={false}
                  hint="The dotted key, for example sending.daily_quota."
                  onChange={(event) => {
                    setKey(event.target.value)
                  }}
                />
                <SelectField
                  label="Value type"
                  value={kind}
                  onChange={(event) => {
                    setKind(event.target.value as PlatformValueKind)
                  }}
                  options={kinds}
                />
                {kind === 'remove' ? null : kind === 'boolean' ? (
                  <SelectField
                    label="Value"
                    value={text}
                    onChange={(event) => {
                      setText(event.target.value)
                    }}
                    options={[
                      { value: '', label: 'Choose…' },
                      { value: 'true', label: 'true' },
                      { value: 'false', label: 'false' },
                    ]}
                  />
                ) : (
                  <Field
                    label="Value"
                    value={text}
                    autoComplete="off"
                    onChange={(event) => {
                      setText(event.target.value)
                    }}
                  />
                )}
              </>
            }
            review={() => {
              if (!settingKeyPattern.test(key)) {
                return {
                  problem:
                    'A setting key is dotted lower-case words, for example sending.daily_quota.',
                }
              }
              const parsed = parsePlatformValue(kind, text)
              if ('problem' in parsed) return { problem: parsed.problem }
              return {
                rows: [
                  ['Scope', 'Platform: every organization without a value of its own'],
                  ['Setting', key],
                  [
                    'New platform value',
                    parsed.value === null ? 'removed (catalog default)' : formatValue(parsed.value),
                  ],
                ],
              }
            }}
            reviewLabel="Review change"
            applyLabel="Set platform value"
            danger
            confirmPhrase={key}
            confirmPhraseLabel={`This affects every organization. Type ${key} to confirm`}
            successMessage="The platform value is saved."
            onApply={async ({ reason, ticket }) => {
              const parsed = parsePlatformValue(kind, text)
              if ('problem' in parsed) throw new Error(parsed.problem)
              setResult(
                await put<PlatformSettingResult>(`/platform/settings/${encodeURIComponent(key)}`, {
                  value: parsed.value,
                  reason,
                  ticket,
                }),
              )
            }}
          />
          {result ? (
            <Notice tone="success" title="The core now reports">
              {result.key} = {formatValue(result.value)}
              {result.platform_value_set ? ' (a platform value is set)' : ' (the catalog default)'}.
            </Notice>
          ) : null}
        </Card>
      ) : (
        <Notice>Your role can read platform defaults but not change them.</Notice>
      )}
    </>
  )
}
