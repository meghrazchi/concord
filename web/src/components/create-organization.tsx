'use client'

import { useState } from 'react'
import { api } from '@/lib/api'
import type { Organization } from '@/lib/types'
import { Skeleton } from './skeleton'
import { Button, Card, ErrorNote, Field, PageHeader, useAction } from './ui'

export function CreateOrganization({ onCreated }: { onCreated: () => void }) {
  const [name, setName] = useState('')
  const [slug, setSlug] = useState('')
  const action = useAction()
  return (
    <Skeleton>
      <div className="w-full max-w-lg">
        <PageHeader
          title="Create your organization"
          lead="You are not a member of any organization yet."
        />
        <Card>
          <form
            onSubmit={(event) => {
              event.preventDefault()
              void action
                .run(async () => {
                  await api<Organization>('POST', '/console/v1/orgs', { body: { name, slug } })
                })
                .then((ok) => {
                  if (ok) onCreated()
                })
            }}
          >
            <ErrorNote error={action.error} />
            <Field
              label="Name"
              value={name}
              onChange={(e) => {
                setName(e.target.value)
              }}
              required
            />
            <Field
              label="Short name (slug)"
              value={slug}
              onChange={(e) => {
                setSlug(e.target.value)
              }}
              required
              hint="Lower-case letters, digits and dashes."
            />
            <Button type="submit" tone="primary" disabled={action.busy}>
              Create organization
            </Button>
          </form>
        </Card>
      </div>
    </Skeleton>
  )
}
