'use client'

import { useState } from 'react'
import { Button, Card, ErrorNote, Field, Notice, useAction } from '@/components/ui'
import { post } from '@/lib/api'
import type { Contact } from '@/lib/types'

/** Sends the double opt-in e-mail through the normal send path and policy. */
export function ConfirmationForm({ contact, onClose }: { contact: Contact; onClose: () => void }) {
  const [from, setFrom] = useState('')
  const [template, setTemplate] = useState('')
  const [sent, setSent] = useState(false)
  const action = useAction()
  return (
    <Card title={`Confirmation e-mail for ${contact.email}`}>
      <form
        onSubmit={(event) => {
          event.preventDefault()
          void action
            .run(async () => {
              await post(`/v1/contacts/${contact.id}/confirmation`, {
                from,
                template_slug: template,
              })
            })
            .then(setSent)
        }}
      >
        <ErrorNote error={action.error} />
        {sent ? <Notice tone="success">The confirmation e-mail was accepted.</Notice> : null}
        <Field
          label="From address"
          type="email"
          value={from}
          required
          hint="An address on a verified domain."
          onChange={(e) => {
            setFrom(e.target.value)
          }}
        />
        <Field
          label="Template slug (optional)"
          value={template}
          onChange={(e) => {
            setTemplate(e.target.value)
          }}
        />
        <div className="flex gap-2">
          <Button type="submit" tone="primary" disabled={action.busy}>
            Send confirmation e-mail
          </Button>
          <Button onClick={onClose}>Close</Button>
        </div>
      </form>
    </Card>
  )
}
