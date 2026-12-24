'use client'

import { ConfirmButton } from '@/components/form-controls'
import { Button } from '@/components/ui'
import { api, post } from '@/lib/api'
import { saveFile } from '@/lib/download'
import type { Contact } from '@/lib/types'

/** The data subject requests on one contact: export and erasure. */
export function ContactActions({
  contact,
  canWrite,
  busy,
  run,
  onErased,
  onConfirm,
}: {
  contact: Contact
  canWrite: boolean
  busy: boolean
  run: (action: () => Promise<void>) => Promise<boolean>
  onErased: () => void
  /** Asks for the confirmation e-mail of a pending contact. */
  onConfirm: () => void
}) {
  return (
    <span className="flex flex-wrap gap-2">
      <Button
        disabled={busy}
        onClick={() =>
          void run(async () => {
            const data = await post<unknown>(`/v1/contacts/${contact.id}/export`, undefined, false)
            saveFile(
              `contact-${contact.id}.json`,
              new Blob([JSON.stringify(data, null, 2)], { type: 'application/json' }),
            )
          })
        }
      >
        Export<span className="sr-only"> {contact.email}</span>
      </Button>
      {canWrite && contact.status === 'pending' ? (
        <Button disabled={busy} onClick={onConfirm}>
          Send confirmation<span className="sr-only"> to {contact.email}</span>
        </Button>
      ) : null}
      {canWrite ? (
        <ConfirmButton
          label="Erase"
          subject={contact.email}
          disabled={busy}
          onConfirm={() =>
            void run(async () => {
              await api('POST', `/v1/contacts/${contact.id}/erase`, { idempotent: true })
              onErased()
            })
          }
        />
      ) : null}
    </span>
  )
}
