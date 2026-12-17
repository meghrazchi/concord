'use client'

import { useState } from 'react'
import { ChangeForm } from '@/components/change-form'
import { Card, Field, Notice, SelectField } from '@/components/ui'
import { post } from '@/lib/api'
import { useSession } from '@/lib/session'
import type { OrganizationResult } from '@/lib/types'

type Action = 'suspend' | 'resume' | 'restore' | 'plan'

const actions: { id: Action; label: string; permission: string }[] = [
  { id: 'suspend', label: 'Suspend', permission: 'admin:org.suspend' },
  { id: 'resume', label: 'Resume', permission: 'admin:org.lifecycle' },
  { id: 'restore', label: 'Restore from pending deletion', permission: 'admin:org.lifecycle' },
  { id: 'plan', label: 'Change plan', permission: 'admin:org.plan' },
]

const suspensionCodes = [
  { value: 'abuse', label: 'Abuse or spam' },
  { value: 'payment', label: 'Unpaid invoices' },
  { value: 'legal', label: 'A legal request' },
  { value: 'security', label: 'A suspected account compromise' },
  { value: 'customer_request', label: 'The customer asked for it' },
]

function Result({ result }: { result: OrganizationResult }) {
  const { organization } = result
  return (
    <Notice tone="success" title="The core now reports">
      Organization {organization.id}: {organization.suspended ? 'suspended' : 'not suspended'}
      {organization.plan ? `, plan ${organization.plan}` : ''}
      {organization.purge_time ? `, pending deletion (purge ${organization.purge_time})` : ''}.
    </Notice>
  )
}

/** Suspend, resume, restore and plan change; each is offered only to the roles that may do it. */
export function LifecycleSection({ org }: { org: string }) {
  const { can } = useSession()
  const allowed = actions.filter((action) => can(action.permission))
  const [chosen, setChosen] = useState<Action>(allowed[0]?.id ?? 'suspend')
  const [code, setCode] = useState('abuse')
  const [plan, setPlan] = useState('')
  const [result, setResult] = useState<OrganizationResult>()
  if (allowed.length === 0) {
    return (
      <Card title="Suspend, resume and plan">
        <Notice>Your role cannot change this organization.</Notice>
      </Card>
    )
  }
  const action = allowed.find((a) => a.id === chosen) ?? allowed[0]
  if (!action) return null
  const call = async (path: string, body: Record<string, unknown>) => {
    setResult(await post<OrganizationResult>(`/organizations/${org}/${path}`, body))
  }
  const fields =
    action.id === 'suspend' ? (
      <SelectField
        label="Suspension code"
        value={code}
        onChange={(event) => {
          setCode(event.target.value)
        }}
        options={suspensionCodes}
      />
    ) : action.id === 'plan' ? (
      <Field
        label="Plan"
        value={plan}
        autoComplete="off"
        hint="A plan name of the catalog, for example starter or growth."
        onChange={(event) => {
          setPlan(event.target.value)
        }}
      />
    ) : (
      <p className="mb-3">
        {action.id === 'resume'
          ? 'Lift the platform suspension. A pending deletion still locks the organization.'
          : 'Cancel a pending deletion. This fails once the 30-day grace period has ended.'}
      </p>
    )
  return (
    <>
      <Card title="Suspend, resume and plan">
        <SelectField
          label="Action"
          value={action.id}
          onChange={(event) => {
            setChosen(event.target.value as Action)
            setResult(undefined)
          }}
          options={allowed.map((a) => ({ value: a.id, label: a.label }))}
        />
        <ChangeForm
          key={action.id}
          fields={fields}
          review={() => {
            if (action.id === 'plan' && !/^[a-z][a-z0-9_-]{0,31}$/.test(plan)) {
              return { problem: 'A plan name is lower-case letters, digits, - and _.' }
            }
            return {
              rows: [
                ['Organization', org],
                ['Action', action.label],
                ...(action.id === 'suspend'
                  ? ([['Code', code]] as const)
                  : action.id === 'plan'
                    ? ([['New plan', plan]] as const)
                    : []),
              ],
            }
          }}
          reviewLabel={`Review: ${action.label.toLowerCase()}`}
          applyLabel={
            action.id === 'suspend'
              ? 'Suspend organization'
              : `Confirm: ${action.label.toLowerCase()}`
          }
          danger={action.id === 'suspend'}
          confirmPhrase={action.id === 'suspend' ? org : undefined}
          successMessage={`Done: ${action.label.toLowerCase()} for ${org}.`}
          onApply={async ({ reason, ticket }) => {
            const justification = { reason, ticket }
            if (action.id === 'suspend') await call('suspend', { ...justification, code })
            else if (action.id === 'plan') await call('plan', { ...justification, plan })
            else await call(action.id, justification)
          }}
        />
        {result ? <Result result={result} /> : null}
      </Card>
    </>
  )
}
