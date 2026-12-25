'use client'

import { useState } from 'react'
import { Button, Card, ErrorNote, ListView, Notice, useAction } from '@/components/ui'
import { post } from '@/lib/api'
import type { Audience } from '@/lib/content-types'
import type { Contact } from '@/lib/types'
import { usePagedList } from '@/lib/use-resource'

export function AudienceMembers({ audience, canWrite }: { audience: Audience; canWrite: boolean }) {
  const members = usePagedList<Contact>('/v1/contacts', { audience_id: audience.id })
  const contacts = usePagedList<Contact>('/v1/contacts')
  const [chosen, setChosen] = useState<string[]>([])
  const [outcome, setOutcome] = useState('')
  const action = useAction()
  const isStatic = audience.kind === 'static'
  const memberIds = new Set(members.data?.map((c) => c.id))
  const candidates = contacts.data?.filter((c) => !memberIds.has(c.id)) ?? []
  return (
    <Card title={`Members of ${audience.name}`}>
      <ErrorNote error={action.error} />
      {outcome ? <Notice tone="success">{outcome}</Notice> : null}
      <ListView
        list={members}
        caption={`Members of ${audience.name}`}
        rowKey={(c) => c.id}
        empty="No members."
        columns={[
          { header: 'Email', cell: (c) => c.email },
          { header: 'Status', cell: (c) => c.status },
          {
            header: 'Actions',
            cell: (c) =>
              canWrite && isStatic ? (
                <Button
                  disabled={action.busy}
                  onClick={() =>
                    void action.run(async () => {
                      await post(`/v1/audiences/${audience.id}/members/remove`, {
                        contact_ids: [c.id],
                      })
                      setOutcome(`${c.email} removed.`)
                      members.reload()
                    })
                  }
                >
                  Remove<span className="sr-only"> {c.email}</span>
                </Button>
              ) : (
                'none'
              ),
          },
        ]}
      />
      {canWrite && isStatic ? (
        <form
          className="mt-4"
          onSubmit={(event) => {
            event.preventDefault()
            void action.run(async () => {
              await post(`/v1/audiences/${audience.id}/members`, { contact_ids: chosen })
              setOutcome(`${String(chosen.length)} contacts added.`)
              setChosen([])
              members.reload()
            })
          }}
        >
          <fieldset className="mb-3">
            <legend className="mb-2 text-sm font-medium">Add contacts</legend>
            {candidates.length === 0 ? <p>Every listed contact is a member.</p> : null}
            {candidates.map((c) => (
              <label key={c.id} className="flex min-h-8 items-center gap-2">
                <input
                  type="checkbox"
                  checked={chosen.includes(c.id)}
                  onChange={(e) => {
                    setChosen((ids) =>
                      e.target.checked ? [...ids, c.id] : ids.filter((id) => id !== c.id),
                    )
                  }}
                />
                {c.email}
              </label>
            ))}
            {contacts.hasMore ? (
              <Button onClick={contacts.loadMore} disabled={contacts.loading}>
                More contacts
              </Button>
            ) : null}
          </fieldset>
          <Button type="submit" tone="primary" disabled={action.busy || chosen.length === 0}>
            Add to audience
          </Button>
        </form>
      ) : null}
    </Card>
  )
}
