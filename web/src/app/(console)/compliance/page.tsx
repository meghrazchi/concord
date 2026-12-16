'use client'

import { useState } from 'react'
import { SettingsPanel } from '@/components/settings-panel'
import {
  Button,
  Card,
  ErrorNote,
  Field,
  Loading,
  NotAvailable,
  PageHeader,
  useAction,
} from '@/components/ui'
import { api, patch } from '@/lib/api'
import { useAccess, useSession } from '@/lib/session'
import type { Organization } from '@/lib/types'
import { useResource } from '@/lib/use-resource'

function Retention({ org, canWrite }: { org: Organization; canWrite: boolean }) {
  const [days, setDays] = useState(String(org.tx_body_purge_days))
  const [saved, setSaved] = useState(false)
  const action = useAction()
  return (
    <form
      onSubmit={(event) => {
        event.preventDefault()
        setSaved(false)
        void action
          .run(async () => {
            await patch(`/console/v1/orgs/${org.id}`, { tx_body_purge_days: Number(days) })
          })
          .then(setSaved)
      }}
    >
      <ErrorNote error={action.error} />
      <Field
        label="Days to keep transactional message bodies"
        type="number"
        min={0}
        value={days}
        onChange={(e) => {
          setDays(e.target.value)
        }}
        disabled={!canWrite}
        hint="After this many days the body of a transactional message is purged; metadata stays."
      />
      {canWrite ? (
        <Button type="submit" tone="primary" disabled={action.busy}>
          Save retention
        </Button>
      ) : null}
      {saved ? (
        <p role="status" className="mt-2">
          Saved.
        </p>
      ) : null}
    </form>
  )
}

export default function CompliancePage() {
  const canWrite = useAccess('compliance') === 'write'
  const { membership } = useSession()
  const org = useResource<Organization>(`org:${membership.org_id}`, (signal) =>
    api('GET', `/console/v1/orgs/${membership.org_id}`, { signal }),
  )
  return (
    <>
      <PageHeader
        title="Compliance and privacy"
        lead="Retention, export, erasure and the audit log."
      />
      <Card title="Retention">
        <Loading resource={org}>{(data) => <Retention org={data} canWrite={canWrite} />}</Loading>
      </Card>
      <SettingsPanel categoryPrefix="retention." title="Retention settings" canWrite={canWrite} />
      <NotAvailable title="The audit log">
        There is no audit log endpoint yet (the API documents it, but it is not served). Staff
        access and staff overrides will appear there when it is.
      </NotAvailable>
      <NotAvailable title="Organization export and erasure">
        The organization-wide privacy endpoints are not built yet. Contacts and mailboxes can be
        exported and erased through the API.
      </NotAvailable>
    </>
  )
}
