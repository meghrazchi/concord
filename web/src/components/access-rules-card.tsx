'use client'

import { useState } from 'react'
import { api, get, type Page } from '@/lib/api'
import type { Setting } from '@/lib/types'
import { useResource } from '@/lib/use-resource'
import { Button, Card, ErrorNote, Field, Loading, useAction } from './ui'

export const accessRuleKeys = [
  'security.mfa_required',
  'security.sso_required',
  'security.ip_allowlist',
]

function Toggle({
  setting,
  label,
  canWrite,
  onSave,
  busy,
}: {
  setting: Setting | undefined
  label: string
  canWrite: boolean
  onSave: (key: string, value: unknown) => void
  busy: boolean
}) {
  if (!setting) return null
  return (
    <label className="mb-3 flex items-center gap-2">
      <input
        type="checkbox"
        className="size-5"
        checked={setting.value === true}
        disabled={busy || !canWrite || !setting.editable}
        onChange={(event) => {
          onSave(setting.key, event.target.checked)
        }}
      />
      <span>{label}</span>
    </label>
  )
}

function Allowlist({
  setting,
  canWrite,
  onSave,
  busy,
}: {
  setting: Setting
  canWrite: boolean
  onSave: (key: string, value: unknown) => void
  busy: boolean
}) {
  const [draft, setDraft] = useState(String(setting.value))
  return (
    <form
      onSubmit={(event) => {
        event.preventDefault()
        onSave(setting.key, draft.trim() === '' ? 'any' : draft)
      }}
    >
      <Field
        label="Allowed IP addresses"
        hint="Comma-separated addresses or CIDR ranges, or “any”. It applies to console sessions and API keys, and must include your own address."
        value={draft}
        disabled={!canWrite || !setting.editable}
        onChange={(e) => {
          setDraft(e.target.value)
        }}
      />
      <Button type="submit" tone="primary" disabled={busy || !canWrite || !setting.editable}>
        Save allowlist
      </Button>
    </form>
  )
}

/** What the organization requires of the members and keys that reach it. */
export function AccessRulesCard({ canWrite }: { canWrite: boolean }) {
  const resource = useResource<Setting[]>('access-rules', async (signal) => {
    const page = await get<Page<Setting>>('/v1/settings', { limit: 100 }, signal)
    return page.data.filter((s) => accessRuleKeys.includes(s.key))
  })
  const action = useAction()
  function save(key: string, value: unknown) {
    void action
      .run(async () => {
        await api('PATCH', `/v1/settings/${key}`, { body: { value } })
      })
      .then((ok) => {
        if (ok) resource.reload()
      })
  }
  return (
    <Card title="Access rules">
      <ErrorNote error={action.error} />
      <Loading resource={resource}>
        {(settings) => {
          const byKey = (key: string) => settings.find((s) => s.key === key)
          const allowlist = byKey('security.ip_allowlist')
          return (
            <>
              <Toggle
                setting={byKey('security.mfa_required')}
                label="Require a second factor from every member"
                canWrite={canWrite}
                busy={action.busy}
                onSave={save}
              />
              <Toggle
                setting={byKey('security.sso_required')}
                label="Require single sign-on (owners keep password and passkey sign-in)"
                canWrite={canWrite}
                busy={action.busy}
                onSave={save}
              />
              {allowlist ? (
                <Allowlist
                  key={String(allowlist.value)}
                  setting={allowlist}
                  canWrite={canWrite}
                  busy={action.busy}
                  onSave={save}
                />
              ) : null}
            </>
          )
        }}
      </Loading>
    </Card>
  )
}
