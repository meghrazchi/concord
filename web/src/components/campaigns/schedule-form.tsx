'use client'

import { useState } from 'react'
import { Button, Card, ErrorNote, Field, useAction } from '@/components/ui'
import { post } from '@/lib/api'
import type { CampaignDetail } from '@/lib/content-types'

/** Scheduling sends mail, so it is a step of its own with a clear button. */
export function ScheduleForm({
  campaign,
  onScheduled,
  onClose,
}: {
  campaign: CampaignDetail
  onScheduled: () => void
  onClose: () => void
}) {
  const [sendAt, setSendAt] = useState('')
  const action = useAction()
  return (
    <Card title={`Send ${campaign.name}`}>
      <form
        onSubmit={(event) => {
          event.preventDefault()
          void action
            .run(async () => {
              await post(
                `/v1/campaigns/${campaign.id}/schedule`,
                // The field is local time; the API takes an instant.
                sendAt ? { send_at: new Date(sendAt).toISOString() } : {},
              )
            })
            .then((ok) => {
              if (ok) onScheduled()
            })
        }}
      >
        <ErrorNote error={action.error} />
        <Field
          label="Send at (your local time)"
          type="datetime-local"
          value={sendAt}
          hint="Leave empty to send now."
          onChange={(e) => {
            setSendAt(e.target.value)
          }}
        />
        <div className="flex gap-2">
          <Button type="submit" tone="primary" disabled={action.busy}>
            {sendAt ? 'Schedule campaign' : 'Send now'}
          </Button>
          <Button onClick={onClose}>Close</Button>
        </div>
      </form>
    </Card>
  )
}
