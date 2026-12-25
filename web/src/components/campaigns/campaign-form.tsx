'use client'

import { useState } from 'react'
import { TextAreaField } from '@/components/form-controls'
import { Button, Card, ErrorNote, Field, Loading, SelectField, useAction } from '@/components/ui'
import { type Page, get, patch, post } from '@/lib/api'
import type { Audience, CampaignDetail } from '@/lib/content-types'
import { parseJsonObject } from '@/lib/json-object'
import type { Domain, Template } from '@/lib/types'
import { useResource } from '@/lib/use-resource'

interface Choices {
  domains: Domain[]
  audiences: Audience[]
  templates: Template[]
}

const limit = 100

async function loadChoices(signal: AbortSignal): Promise<Choices> {
  const [domains, audiences, templates] = await Promise.all([
    get<Page<Domain>>('/v1/domains', { limit }, signal),
    get<Page<Audience>>('/v1/audiences', { limit }, signal),
    get<Page<Template>>('/v1/templates', { limit }, signal),
  ])
  return {
    domains: domains.data.filter((d) => d.status === 'active'),
    audiences: audiences.data,
    // A campaign needs a published marketing template.
    templates: templates.data.filter((t) => t.stream !== 'transactional' && t.active_version > 0),
  }
}

const options = (placeholder: string, items: readonly { value: string; label: string }[]) => [
  { value: '', label: placeholder },
  ...items,
]

function Form({
  campaign,
  choices,
  onSaved,
  onClose,
}: {
  campaign?: CampaignDetail
  choices: Choices
  onSaved: () => void
  onClose: () => void
}) {
  const [name, setName] = useState(campaign?.name ?? '')
  const [domainId, setDomainId] = useState(campaign?.domain_id ?? '')
  const [audienceId, setAudienceId] = useState(campaign?.audience_id ?? '')
  const [template, setTemplate] = useState(campaign?.template_slug ?? '')
  const [from, setFrom] = useState(campaign?.from ?? '')
  const [variables, setVariables] = useState(
    campaign && Object.keys(campaign.variables).length > 0
      ? JSON.stringify(campaign.variables, null, 2)
      : '',
  )
  const action = useAction()
  return (
    <form
      onSubmit={(event) => {
        event.preventDefault()
        void action
          .run(async () => {
            const body = {
              name,
              domain_id: domainId,
              audience_id: audienceId,
              template_slug: template,
              from,
              variables: parseJsonObject(variables, 'Variables'),
            }
            if (campaign) await patch(`/v1/campaigns/${campaign.id}`, body)
            else await post('/v1/campaigns', body)
          })
          .then((ok) => {
            if (ok) onSaved()
          })
      }}
    >
      <ErrorNote error={action.error} />
      <Field
        label="Campaign name"
        value={name}
        required
        onChange={(e) => {
          setName(e.target.value)
        }}
      />
      <SelectField
        label="Sending domain"
        value={domainId}
        required
        onChange={(e) => {
          setDomainId(e.target.value)
        }}
        options={options(
          'Choose a verified domain',
          choices.domains.map((d) => ({ value: d.id, label: d.name })),
        )}
      />
      <Field
        label="From address"
        type="email"
        value={from}
        required
        hint="An address on the sending domain."
        onChange={(e) => {
          setFrom(e.target.value)
        }}
      />
      <SelectField
        label="Audience"
        value={audienceId}
        required
        onChange={(e) => {
          setAudienceId(e.target.value)
        }}
        options={options(
          'Choose an audience',
          choices.audiences.map((a) => ({ value: a.id, label: a.name })),
        )}
      />
      <SelectField
        label="Template"
        value={template}
        required
        onChange={(e) => {
          setTemplate(e.target.value)
        }}
        options={options(
          'Choose a published marketing template',
          choices.templates.map((t) => ({ value: t.slug, label: t.name })),
        )}
      />
      <TextAreaField
        label="Variables (JSON, optional)"
        value={variables}
        hint="The same for every recipient; a contact's attributes win."
        onChange={(e) => {
          setVariables(e.target.value)
        }}
      />
      <div className="flex gap-2">
        <Button type="submit" tone="primary" disabled={action.busy}>
          Save draft
        </Button>
        <Button onClick={onClose}>Close</Button>
      </div>
    </form>
  )
}

export function CampaignForm(props: {
  campaign?: CampaignDetail
  onSaved: () => void
  onClose: () => void
}) {
  const choices = useResource<Choices>('campaign-choices', loadChoices)
  return (
    <Card title={props.campaign ? `Edit campaign ${props.campaign.name}` : 'New campaign'}>
      <Loading resource={choices}>{(data) => <Form {...props} choices={data} />}</Loading>
    </Card>
  )
}
