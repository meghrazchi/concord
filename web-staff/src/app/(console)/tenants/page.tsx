'use client'

import { useState } from 'react'
import { CreditsSection } from '@/components/tenant/credits-section'
import { LifecycleSection } from '@/components/tenant/lifecycle-section'
import { SettingsSection } from '@/components/tenant/settings-section'
import { Button, Card, Field, NotAvailable, Notice, PageHeader } from '@/components/ui'
import { organizationIdProblem } from '@/lib/justification'

export default function TenantsPage() {
  const [typed, setTyped] = useState('')
  const [org, setOrg] = useState<string>()
  const [problem, setProblem] = useState<string>()
  return (
    <>
      <PageHeader
        title="Tenants"
        lead="Open one organization by its ID to read its settings and credits and to change them."
      />
      <Card title="Organization">
        <form
          onSubmit={(event) => {
            event.preventDefault()
            const id = typed.trim()
            const issue = organizationIdProblem(id)
            setProblem(issue)
            setOrg(issue ? undefined : id)
          }}
        >
          {problem ? <Notice tone="error">{problem}</Notice> : null}
          <Field
            label="Organization ID"
            value={typed}
            autoComplete="off"
            spellCheck={false}
            hint="For example org_abc123. Reads are audited by the core."
            onChange={(event) => {
              setTyped(event.target.value)
            }}
          />
          <Button type="submit" tone="primary">
            Open organization
          </Button>
        </form>
        <div className="mt-4">
          <NotAvailable title="The organization list and detail">
            The core has no operation to list or search organizations, so an organization is opened
            by its ID.
          </NotAvailable>
        </div>
      </Card>
      {org ? (
        <div key={org}>
          <h2 className="mb-4 text-xl font-semibold">
            <code>{org}</code>
          </h2>
          <LifecycleSection org={org} />
          <SettingsSection org={org} />
          <CreditsSection org={org} />
        </div>
      ) : null}
    </>
  )
}
