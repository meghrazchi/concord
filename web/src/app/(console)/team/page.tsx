'use client'

import { useState } from 'react'
import {
  Badge,
  Button,
  Card,
  DataTable,
  ErrorNote,
  Field,
  Loading,
  PageHeader,
  SelectField,
  useAction,
} from '@/components/ui'
import { api, del, patch, post } from '@/lib/api'
import { formatDateTime } from '@/lib/format'
import { useAccess, useSession } from '@/lib/session'
import type { Invitation, Membership, Role } from '@/lib/types'
import { useResource } from '@/lib/use-resource'

const roles: Role[] = ['owner', 'admin', 'developer', 'marketer', 'mailbox_user']
const roleOptions = roles.map((role) => ({ value: role, label: role }))

export default function TeamPage() {
  const { membership, session } = useSession()
  const canWrite = useAccess('team') === 'write'
  const org = membership.org_id
  const members = useResource<{ data: Membership[] }>(`members:${org}`, (signal) =>
    api('GET', `/console/v1/orgs/${org}/members`, { signal }),
  )
  const invitations = useResource<{ data: Invitation[] }>(`invitations:${org}`, (signal) =>
    api('GET', `/console/v1/orgs/${org}/invitations`, { signal }),
  )
  const [email, setEmail] = useState('')
  const [role, setRole] = useState<Role>('developer')
  const action = useAction()
  const reloadAll = () => {
    members.reload()
    invitations.reload()
  }
  return (
    <>
      <PageHeader
        title="Team and roles"
        lead="Members of the organization and the roles that decide what they can do."
      />
      <ErrorNote error={action.error} />
      <Card title="Members">
        <Loading resource={members}>
          {(page) => (
            <DataTable
              caption="Members"
              rows={page.data}
              rowKey={(m) => m.user_id}
              columns={[
                { header: 'Member', cell: (m) => m.email ?? m.user_id },
                {
                  header: 'Role',
                  cell: (m) =>
                    canWrite && m.user_id !== session.user.id ? (
                      <select
                        aria-label={`Role of ${m.email ?? m.user_id}`}
                        className="rounded border border-neutral-500 bg-white px-2 py-1"
                        value={m.role}
                        disabled={action.busy}
                        onChange={(e) =>
                          void action
                            .run(async () => {
                              await patch(`/console/v1/orgs/${org}/members/${m.user_id}`, {
                                role: e.target.value,
                              })
                            })
                            .then(reloadAll)
                        }
                      >
                        {roleOptions.map((o) => (
                          <option key={o.value} value={o.value}>
                            {o.label}
                          </option>
                        ))}
                      </select>
                    ) : (
                      <Badge>{m.role}</Badge>
                    ),
                },
                { header: 'Since', cell: (m) => formatDateTime(m.created_at) },
                {
                  header: 'Actions',
                  cell: (m) =>
                    canWrite && m.user_id !== session.user.id ? (
                      <Button
                        tone="danger"
                        disabled={action.busy}
                        onClick={() => {
                          if (window.confirm('Remove this member?'))
                            void action
                              .run(async () => {
                                await del(`/console/v1/orgs/${org}/members/${m.user_id}`)
                              })
                              .then(reloadAll)
                        }}
                      >
                        Remove<span className="sr-only"> {m.email ?? m.user_id}</span>
                      </Button>
                    ) : null,
                },
              ]}
            />
          )}
        </Loading>
      </Card>
      {canWrite ? (
        <Card title="Invite a member">
          <form
            onSubmit={(event) => {
              event.preventDefault()
              void action
                .run(async () => {
                  await post(`/console/v1/orgs/${org}/invitations`, { email, role }, false)
                  setEmail('')
                })
                .then(reloadAll)
            }}
          >
            <Field
              label="Email address"
              type="email"
              value={email}
              onChange={(e) => {
                setEmail(e.target.value)
              }}
              required
              hint="The invitation is e-mailed and valid for 7 days."
            />
            <SelectField
              label="Role"
              value={role}
              onChange={(e) => {
                setRole(e.target.value as Role)
              }}
              options={roleOptions}
            />
            <Button type="submit" tone="primary" disabled={action.busy}>
              Send invitation
            </Button>
          </form>
        </Card>
      ) : null}
      <Card title="Open invitations">
        <Loading resource={invitations}>
          {(page) => (
            <DataTable
              caption="Open invitations"
              rows={page.data}
              rowKey={(i) => i.id}
              empty="No open invitations."
              columns={[
                { header: 'Address', cell: (i) => i.email },
                { header: 'Role', cell: (i) => i.role },
                { header: 'Expires', cell: (i) => formatDateTime(i.expires_at) },
                {
                  header: 'Actions',
                  cell: (i) =>
                    canWrite ? (
                      <Button
                        disabled={action.busy}
                        onClick={() =>
                          void action
                            .run(async () => {
                              await del(`/console/v1/orgs/${org}/invitations/${i.id}`)
                            })
                            .then(reloadAll)
                        }
                      >
                        Withdraw<span className="sr-only"> invitation for {i.email}</span>
                      </Button>
                    ) : null,
                },
              ]}
            />
          )}
        </Loading>
      </Card>
    </>
  )
}
