'use client'

import { useState } from 'react'
import { TextAreaField } from '@/components/form-controls'
import { Button, Card, ErrorNote, Field, Notice, SelectField, useAction } from '@/components/ui'
import { post } from '@/lib/api'
import { parseJsonObject } from '@/lib/json-object'

/** Adds a contact or updates the one with the same address. */
export function ContactForm({ onSaved }: { onSaved: () => void }) {
  const [email, setEmail] = useState('')
  const [source, setSource] = useState('')
  const [consentDate, setConsentDate] = useState('')
  const [provenance, setProvenance] = useState('unknown')
  const [timezone, setTimezone] = useState('')
  const [attributes, setAttributes] = useState('')
  const [saved, setSaved] = useState('')
  const action = useAction()
  return (
    <Card title="Add or update a contact">
      <form
        onSubmit={(event) => {
          event.preventDefault()
          setSaved('')
          void action.run(async () => {
            await post('/v1/contacts', {
              email,
              provenance,
              timezone,
              attributes: parseJsonObject(attributes, 'Attributes'),
              consent: { source, at: `${consentDate}T00:00:00Z` },
            })
            setSaved(`${email} saved.`)
            setEmail('')
            onSaved()
          })
        }}
      >
        <ErrorNote error={action.error} />
        {saved ? <Notice tone="success">{saved}</Notice> : null}
        <Field
          label="Contact email"
          type="email"
          value={email}
          required
          onChange={(e) => {
            setEmail(e.target.value)
          }}
        />
        <Field
          label="Consent source"
          value={source}
          required
          hint="Where the person agreed, for example signup-form."
          onChange={(e) => {
            setSource(e.target.value)
          }}
        />
        <Field
          label="Consent date"
          type="date"
          value={consentDate}
          required
          onChange={(e) => {
            setConsentDate(e.target.value)
          }}
        />
        <SelectField
          label="Consent evidence"
          value={provenance}
          onChange={(e) => {
            setProvenance(e.target.value)
          }}
          options={[
            { value: 'unknown', label: 'Unknown: stays pending until confirmed' },
            { value: 'known', label: 'Known: subscribed at once' },
          ]}
        />
        <Field
          label="Time zone (optional)"
          value={timezone}
          hint="An IANA name such as Europe/Berlin."
          onChange={(e) => {
            setTimezone(e.target.value)
          }}
        />
        <TextAreaField
          label="Attributes (JSON, optional)"
          value={attributes}
          onChange={(e) => {
            setAttributes(e.target.value)
          }}
        />
        <Button type="submit" tone="primary" disabled={action.busy}>
          Save contact
        </Button>
      </form>
    </Card>
  )
}
