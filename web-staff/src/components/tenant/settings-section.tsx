'use client'

import { useState } from 'react'
import { ChangeForm } from '@/components/change-form'
import { Badge, Button, Card, DataTable, Field, Loading, SelectField } from '@/components/ui'
import { get, post, put } from '@/lib/api'
import { enumName, formatTime, formatValue, utcTimeOf } from '@/lib/format'
import { useSession } from '@/lib/session'
import { describeRange, parseSettingValue, settingTypeName } from '@/lib/settings'
import type { OrganizationSettings, StaffSetting } from '@/lib/types'
import { useResource } from '@/lib/use-resource'

interface Target {
  setting: StaffSetting
  mode: 'set' | 'clear'
}

function ValueInput({
  setting,
  value,
  onChange,
}: {
  setting: StaffSetting['setting']
  value: string
  onChange: (value: string) => void
}) {
  const kind = settingTypeName(setting.type)
  const hint = describeRange(setting)
  if (kind === 'bool' || kind === 'enum') {
    const choices = kind === 'bool' ? ['true', 'false'] : (setting.range?.allowed ?? [])
    return (
      <SelectField
        label="Override value"
        value={value}
        onChange={(event) => {
          onChange(event.target.value)
        }}
        options={[{ value: '', label: 'Choose…' }, ...choices.map((c) => ({ value: c, label: c }))]}
      />
    )
  }
  return (
    <Field
      label="Override value"
      value={value}
      hint={hint}
      autoComplete="off"
      onChange={(event) => {
        onChange(event.target.value)
      }}
    />
  )
}

function ChangeSetting({
  org,
  target,
  onDone,
}: {
  org: string
  target: Target
  onDone: () => void
}) {
  const { setting } = target.setting
  const [value, setValue] = useState('')
  const [expires, setExpires] = useState('')
  const path = `/organizations/${org}/settings/${encodeURIComponent(setting.key)}/override`
  if (target.mode === 'clear') {
    return (
      <ChangeForm
        fields={<p className="mb-3">Remove the staff override of {setting.key}.</p>}
        review={() => ({
          rows: [
            ['Organization', org],
            ['Setting', setting.key],
            ['Action', 'Clear the staff override'],
            ['Override now', formatValue(target.setting.override?.value)],
          ],
        })}
        reviewLabel="Review"
        applyLabel="Clear override"
        successMessage={`The override of ${setting.key} is cleared.`}
        onApply={async ({ reason, ticket }) => {
          await post(`${path}/clear`, { reason, ticket })
          onDone()
        }}
      />
    )
  }
  return (
    <ChangeForm
      fields={
        <>
          <ValueInput setting={setting} value={value} onChange={setValue} />
          <Field
            label="Expires (UTC, optional)"
            type="datetime-local"
            value={expires}
            hint="Leave empty for no expiry. The core allows at most one year."
            onChange={(event) => {
              setExpires(event.target.value)
            }}
          />
        </>
      }
      review={() => {
        const parsed = parseSettingValue(setting.type, value, setting.range)
        if ('problem' in parsed) return { problem: parsed.problem }
        return {
          rows: [
            ['Organization', org],
            ['Setting', setting.key],
            ['Value now', formatValue(setting.value)],
            ['Value after', formatValue(parsed.value)],
            ['Expires', expires ? (utcTimeOf(expires) ?? 'invalid') : 'never'],
          ],
        }
      }}
      reviewLabel="Review override"
      applyLabel="Apply override"
      successMessage={`The override of ${setting.key} is set.`}
      onApply={async ({ reason, ticket }) => {
        const parsed = parseSettingValue(setting.type, value, setting.range)
        if ('problem' in parsed) throw new Error(parsed.problem)
        await put(path, {
          value: parsed.value,
          reason,
          ticket,
          ...(expires ? { expires_at: utcTimeOf(expires) } : {}),
        })
        onDone()
      }}
    />
  )
}

/** The settings of one organization with their source, and staff overrides (admin writes). */
export function SettingsSection({ org }: { org: string }) {
  const { can } = useSession()
  const canWrite = can('admin:settings.write')
  const [filter, setFilter] = useState('')
  const [target, setTarget] = useState<Target>()
  const settings = useResource<OrganizationSettings>(`settings:${org}`, (signal) =>
    get<OrganizationSettings>(`/organizations/${org}/settings`, undefined, signal),
  )
  return (
    <>
      <Card title="Settings">
        <Field
          label="Filter by key"
          value={filter}
          autoComplete="off"
          onChange={(event) => {
            setFilter(event.target.value)
          }}
        />
        <Loading resource={settings}>
          {(data) => (
            <DataTable
              caption={`Settings of ${org}`}
              empty="No setting matches."
              rows={(data.settings ?? []).filter((s) => s.setting.key.includes(filter.trim()))}
              rowKey={(row) => row.setting.key}
              columns={[
                { header: 'Key', cell: (row) => <code>{row.setting.key}</code> },
                { header: 'Value', cell: (row) => formatValue(row.setting.value) },
                {
                  header: 'Source',
                  cell: (row) => <Badge>{enumName(row.setting.source, 'SETTING_SOURCE_')}</Badge>,
                },
                {
                  header: 'Staff override',
                  cell: (row) =>
                    row.override ? (
                      <span>
                        {formatValue(row.override.value)}
                        {row.override.expired ? ' (expired)' : ''}
                        <br />
                        <span className="text-neutral-700">
                          {row.override.reason}, ticket {row.override.ticket}, expires{' '}
                          {formatTime(row.override.expire_time)}
                        </span>
                      </span>
                    ) : (
                      'none'
                    ),
                },
                ...(canWrite
                  ? [
                      {
                        header: 'Change',
                        cell: (row: StaffSetting) => (
                          <span className="flex flex-wrap gap-2">
                            <Button
                              aria-label={`Override ${row.setting.key}`}
                              onClick={() => {
                                setTarget({ setting: row, mode: 'set' })
                              }}
                            >
                              Override
                            </Button>
                            {row.override ? (
                              <Button
                                aria-label={`Clear the override of ${row.setting.key}`}
                                onClick={() => {
                                  setTarget({ setting: row, mode: 'clear' })
                                }}
                              >
                                Clear
                              </Button>
                            ) : null}
                          </span>
                        ),
                      },
                    ]
                  : []),
              ]}
            />
          )}
        </Loading>
      </Card>
      {target ? (
        <Card
          title={`${target.mode === 'set' ? 'Override' : 'Clear the override of'} ${target.setting.setting.key}`}
        >
          <ChangeSetting
            key={`${target.mode}:${target.setting.setting.key}`}
            org={org}
            target={target}
            onDone={settings.reload}
          />
        </Card>
      ) : null}
    </>
  )
}
