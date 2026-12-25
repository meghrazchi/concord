'use client'

import { useState } from 'react'
import { ConfirmButton } from '@/components/form-controls'
import { Button, Card, ErrorNote, ListView, useAction } from '@/components/ui'
import { del } from '@/lib/api'
import type { Audience } from '@/lib/content-types'
import { usePagedList } from '@/lib/use-resource'
import { AudienceForm } from './audience-form'
import { AudienceMembers } from './audience-members'

type Open =
  { view: 'new' } | { view: 'edit'; audience: Audience } | { view: 'members'; audience: Audience }

export function Audiences({ canWrite }: { canWrite: boolean }) {
  const list = usePagedList<Audience>('/v1/audiences')
  const [open, setOpen] = useState<Open>()
  const action = useAction()
  const close = () => {
    setOpen(undefined)
  }
  return (
    <>
      <Card
        title="Audiences"
        actions={
          canWrite ? (
            <Button
              onClick={() => {
                setOpen({ view: 'new' })
              }}
            >
              New audience
            </Button>
          ) : null
        }
      >
        <ErrorNote error={action.error} />
        <ListView
          list={list}
          caption="Audiences"
          rowKey={(a) => a.id}
          empty="No audiences yet."
          columns={[
            { header: 'Name', cell: (a) => a.name },
            { header: 'Kind', cell: (a) => a.kind },
            {
              header: 'Actions',
              cell: (a) => (
                <span className="flex flex-wrap gap-2">
                  <Button
                    onClick={() => {
                      setOpen({ view: 'members', audience: a })
                    }}
                  >
                    Members<span className="sr-only"> of {a.name}</span>
                  </Button>
                  {canWrite ? (
                    <>
                      <Button
                        onClick={() => {
                          setOpen({ view: 'edit', audience: a })
                        }}
                      >
                        Edit<span className="sr-only"> {a.name}</span>
                      </Button>
                      <ConfirmButton
                        label="Delete"
                        subject={a.name}
                        disabled={action.busy}
                        onConfirm={() =>
                          void action.run(async () => {
                            await del(`/v1/audiences/${a.id}`)
                            close()
                            list.reload()
                          })
                        }
                      />
                    </>
                  ) : null}
                </span>
              ),
            },
          ]}
        />
      </Card>
      {open?.view === 'members' ? (
        <AudienceMembers key={open.audience.id} audience={open.audience} canWrite={canWrite} />
      ) : null}
      {open?.view === 'new' || open?.view === 'edit' ? (
        <AudienceForm
          key={open.view === 'edit' ? open.audience.id : 'new'}
          audience={open.view === 'edit' ? open.audience : undefined}
          onClose={close}
          onSaved={() => {
            close()
            list.reload()
          }}
        />
      ) : null}
    </>
  )
}
