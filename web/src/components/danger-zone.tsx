'use client'

import { useState } from 'react'
import { Button, ErrorNote, Field, useAction } from '@/components/ui'
import { del, post } from '@/lib/api'
import type { Organization } from '@/lib/types'

/** Deletes the organization; only its owner is shown this. */
export function DeleteOrganization({
  org,
  onDeleted,
}: {
  org: Organization
  onDeleted: () => void
}) {
  const [slug, setSlug] = useState('')
  const action = useAction()
  return (
    <form
      onSubmit={(event) => {
        event.preventDefault()
        void action
          .run(async () => {
            await del(`/console/v1/orgs/${org.id}?confirm=${encodeURIComponent(slug)}`)
          })
          .then((ok) => {
            if (ok) onDeleted()
          })
      }}
    >
      <p className="mb-3">
        The organization is locked at once and its data is erased after 30 days. Until then Concord
        support can restore it. The audit log is kept for 24 months.
      </p>
      <ErrorNote error={action.error} />
      <Field
        label={`Type ${org.slug} to confirm`}
        value={slug}
        onChange={(e) => {
          setSlug(e.target.value)
        }}
        autoComplete="off"
      />
      <Button type="submit" tone="danger" disabled={action.busy || slug !== org.slug}>
        Delete organization
      </Button>
    </form>
  )
}

/** Erases the signed-in person's account after they repeat who they are. */
export function EraseAccount({ onErased }: { onErased: () => void }) {
  const [email, setEmail] = useState('')
  const [password, setPassword] = useState('')
  const action = useAction()
  return (
    <form
      onSubmit={(event) => {
        event.preventDefault()
        void action
          .run(async () => {
            await post(
              '/console/v1/account/erase',
              { confirm_email: email, current_password: password },
              false,
            )
          })
          .then((ok) => {
            if (ok) onErased()
          })
      }}
    >
      <p className="mb-3">
        This removes your address, sign-in methods, sessions and memberships, and cannot be undone.
        If you are the only owner of an organization, hand it over or delete it first.
      </p>
      <ErrorNote error={action.error} />
      <Field
        label="Your email address"
        type="email"
        value={email}
        onChange={(e) => {
          setEmail(e.target.value)
        }}
        autoComplete="off"
        required
      />
      <Field
        label="Your password"
        type="password"
        value={password}
        onChange={(e) => {
          setPassword(e.target.value)
        }}
        autoComplete="current-password"
        required
      />
      <Button type="submit" tone="danger" disabled={action.busy}>
        Erase my account
      </Button>
    </form>
  )
}
