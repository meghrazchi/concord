'use client'

import { Button, ErrorNote, useAction } from '@/components/ui'
import { formatBytes } from '@/lib/format'
import { type Attachment, type MailCredentials, downloadAttachment } from '@/lib/jmap'
import { saveFile } from '@/lib/download'

export function Attachments({
  credentials,
  accountId,
  attachments,
}: {
  credentials: MailCredentials
  accountId: string
  attachments: readonly Attachment[]
}) {
  const action = useAction()
  if (attachments.length === 0) return null
  return (
    <section aria-label="Attachments" className="mt-4">
      <h3 className="mb-2 font-semibold">Attachments</h3>
      <ErrorNote error={action.error} />
      <ul className="space-y-2">
        {attachments.map((attachment, index) => {
          const name = attachment.name ?? `attachment-${String(index + 1)}`
          return (
            <li key={attachment.blobId} className="flex flex-wrap items-center gap-2">
              <span className="break-all">
                {name} ({formatBytes(attachment.size)})
              </span>
              <Button
                disabled={action.busy}
                onClick={() =>
                  void action.run(async () => {
                    saveFile(
                      name,
                      await downloadAttachment(credentials, accountId, attachment.blobId, name),
                    )
                  })
                }
              >
                Download<span className="sr-only"> {name}</span>
              </Button>
            </li>
          )
        })}
      </ul>
    </section>
  )
}
