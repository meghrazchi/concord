'use client'

import Link from 'next/link'
import { Suspense, lazy, useState } from 'react'
import { MessageFrame } from '@/components/message-frame'
import { Button, Card, ErrorNote, Field, Notice, useAction } from '@/components/ui'
import { formatDateTime } from '@/lib/format'
import {
  type JmapMailbox,
  type MailCredentials,
  type MessageBody,
  type MessageSummary,
  listMailboxes,
  listMessages,
  markRead,
  openSession,
  pageSize,
  readMessage,
  sendPlainText,
} from '@/lib/jmap'
import { useResource } from '@/lib/use-resource'

const Attachments = lazy(async () => ({
  default: (await import('@/components/webmail/attachments')).Attachments,
}))
const MailSearch = lazy(async () => ({
  default: (await import('@/components/webmail/mail-search')).MailSearch,
}))

interface Connection {
  credentials: MailCredentials
  accountId: string
}

function SignIn({ onSignedIn }: { onSignedIn: (connection: Connection) => void }) {
  const [address, setAddress] = useState('')
  const [password, setPassword] = useState('')
  const action = useAction()
  return (
    <Card title="Sign in to your mailbox">
      <p className="mb-3 text-neutral-700">
        Use your mailbox address and an app password. The password stays in this page&apos;s memory
        and is forgotten when you sign out or close the tab.
      </p>
      <form
        onSubmit={(event) => {
          event.preventDefault()
          const credentials = { address, password }
          void action.run(async () => {
            const { accountId } = await openSession(credentials)
            onSignedIn({ credentials, accountId })
          })
        }}
      >
        <ErrorNote error={action.error} />
        <Field
          label="Mailbox address"
          type="email"
          value={address}
          onChange={(e) => {
            setAddress(e.target.value)
          }}
          autoComplete="username"
          required
        />
        <Field
          label="App password"
          type="password"
          value={password}
          onChange={(e) => {
            setPassword(e.target.value)
          }}
          autoComplete="current-password"
          required
        />
        <Button type="submit" tone="primary" disabled={action.busy}>
          Sign in
        </Button>
      </form>
    </Card>
  )
}

function Compose({ connection, onDone }: { connection: Connection; onDone: () => void }) {
  const [to, setTo] = useState('')
  const [subject, setSubject] = useState('')
  const [text, setText] = useState('')
  const [sent, setSent] = useState(false)
  const action = useAction()
  return (
    <Card title="New message">
      <form
        onSubmit={(event) => {
          event.preventDefault()
          void action
            .run(async () => {
              await sendPlainText(connection.credentials, connection.accountId, {
                to: to
                  .split(',')
                  .map((a) => a.trim())
                  .filter(Boolean),
                subject,
                text,
              })
            })
            .then((ok) => {
              setSent(ok)
            })
        }}
      >
        <ErrorNote error={action.error} />
        {sent ? (
          <Notice tone="success">The message was handed to the mail server for sending.</Notice>
        ) : null}
        <Field
          label="To"
          value={to}
          onChange={(e) => {
            setTo(e.target.value)
          }}
          hint="Separate addresses with commas."
          required
        />
        <Field
          label="Subject"
          value={subject}
          onChange={(e) => {
            setSubject(e.target.value)
          }}
          required
        />
        <div className="mb-3">
          <label htmlFor="compose-body" className="mb-1 block text-sm font-medium">
            Message (plain text)
          </label>
          <textarea
            id="compose-body"
            rows={8}
            className="block w-full max-w-2xl rounded-md border border-neutral-500 bg-white p-3"
            value={text}
            onChange={(e) => {
              setText(e.target.value)
            }}
            required
          />
        </div>
        <div className="flex gap-2">
          <Button type="submit" tone="primary" disabled={action.busy}>
            Send
          </Button>
          <Button onClick={onDone}>Close</Button>
        </div>
      </form>
    </Card>
  )
}

function Reader({ connection, id }: { connection: Connection; id: string }) {
  const message = useResource<MessageBody>(`message:${id}`, async () => {
    const body = await readMessage(connection.credentials, connection.accountId, id)
    await markRead(connection.credentials, connection.accountId, id).catch(() => undefined)
    return body
  })
  if (message.error) return <ErrorNote error={message.error} />
  const data = message.data
  if (!data) return <p role="status">Loading…</p>
  const htmlPart = data.htmlBody[0]
  const html = htmlPart ? data.bodyValues[htmlPart.partId]?.value : undefined
  const textPart = data.textBody[0]
  const text = textPart ? data.bodyValues[textPart.partId]?.value : undefined
  const sender = data.from?.[0]
  return (
    <article aria-label="Message">
      <h2 className="text-xl font-semibold">{data.subject ?? '(no subject)'}</h2>
      <p className="mb-3 text-sm text-neutral-700">
        From {sender ? `${sender.name ?? ''} <${sender.email}>` : 'unknown'} ·{' '}
        {formatDateTime(data.receivedAt)}
      </p>
      {html && htmlPart?.type === 'text/html' ? (
        <MessageFrame html={html} title="Message content" />
      ) : (
        <pre className="font-sans break-words whitespace-pre-wrap">{text ?? data.preview}</pre>
      )}
      <Suspense fallback={<p role="status">Loading…</p>}>
        <Attachments
          credentials={connection.credentials}
          accountId={connection.accountId}
          attachments={data.attachments ?? []}
        />
      </Suspense>
    </article>
  )
}

function Inbox({ connection, onSignOut }: { connection: Connection; onSignOut: () => void }) {
  const mailboxes = useResource<JmapMailbox[]>('mailboxes', () =>
    listMailboxes(connection.credentials, connection.accountId),
  )
  const [mailboxId, setMailboxId] = useState<string>()
  const [position, setPosition] = useState(0)
  const [openId, setOpenId] = useState<string>()
  const [composing, setComposing] = useState(false)
  const activeMailbox =
    mailboxes.data?.find((m) => m.id === mailboxId) ??
    mailboxes.data?.find((m) => m.role === 'inbox') ??
    mailboxes.data?.[0]
  const activeId = activeMailbox?.id
  const messages = useResource<{ messages: MessageSummary[]; total: number } | undefined>(
    `messages:${activeId ?? ''}:${String(position)}`,
    async () =>
      activeId
        ? listMessages(connection.credentials, connection.accountId, activeId, position)
        : undefined,
  )
  return (
    <div className="md:grid md:grid-cols-[14rem_1fr] md:gap-6">
      <nav aria-label="Mailboxes" className="mb-4">
        <Button
          tone="primary"
          className="mb-3 w-full"
          onClick={() => {
            setComposing(true)
          }}
        >
          Compose
        </Button>
        <ErrorNote error={mailboxes.error} />
        <ul>
          {mailboxes.data?.map((m) => (
            <li key={m.id}>
              <button
                type="button"
                aria-current={m.id === activeId ? 'page' : undefined}
                className={`flex w-full justify-between rounded px-3 py-2 text-left text-sm ${m.id === activeId ? 'bg-brand-amber font-semibold text-black' : 'hover:bg-neutral-200'}`}
                onClick={() => {
                  setMailboxId(m.id)
                  setPosition(0)
                  setOpenId(undefined)
                  setComposing(false)
                }}
              >
                <span>{m.name}</span>
                {m.unreadEmails > 0 ? (
                  <span>
                    {m.unreadEmails}
                    <span className="sr-only"> unread</span>
                  </span>
                ) : null}
              </button>
            </li>
          ))}
        </ul>
        <Button className="mt-4 w-full" onClick={onSignOut}>
          Sign out of webmail
        </Button>
      </nav>
      <div>
        {composing ? (
          <Compose
            connection={connection}
            onDone={() => {
              setComposing(false)
            }}
          />
        ) : null}
        <Card title={activeMailbox?.name ?? 'Messages'}>
          <ErrorNote error={messages.error} />
          {messages.data ? (
            messages.data.messages.length === 0 ? (
              <p>No messages.</p>
            ) : (
              <ul>
                {messages.data.messages.map((m) => (
                  <li key={m.id} className="border-b border-neutral-200">
                    <button
                      type="button"
                      className="block w-full px-2 py-2 text-left hover:bg-neutral-100"
                      onClick={() => {
                        setOpenId(m.id)
                      }}
                    >
                      <span className={m.keywords.$seen ? '' : 'font-bold'}>
                        {m.from?.[0]?.name ?? m.from?.[0]?.email ?? 'unknown'} ·{' '}
                        {m.subject ?? '(no subject)'}
                      </span>
                      <span className="block truncate text-sm text-neutral-700">{m.preview}</span>
                    </button>
                  </li>
                ))}
              </ul>
            )
          ) : messages.error ? null : (
            <p role="status">Loading…</p>
          )}
          {messages.data ? (
            <div className="mt-3 flex gap-2">
              <Button
                disabled={position === 0}
                onClick={() => {
                  setPosition(Math.max(0, position - pageSize))
                }}
              >
                Newer
              </Button>
              <Button
                disabled={position + pageSize >= messages.data.total}
                onClick={() => {
                  setPosition(position + pageSize)
                }}
              >
                Older
              </Button>
            </div>
          ) : null}
        </Card>
        {openId ? (
          <Card>
            <Reader key={openId} connection={connection} id={openId} />
          </Card>
        ) : null}
      </div>
    </div>
  )
}

export default function WebmailPage() {
  const [connection, setConnection] = useState<Connection>()
  return (
    <main id="main" className="mx-auto max-w-6xl p-6">
      <header className="mb-6 flex items-center justify-between">
        <h1 className="text-2xl font-bold">Webmail</h1>
        <Link href="/" className="font-medium text-blue-800 underline">
          Back to the console
        </Link>
      </header>
      <Notice title="A minimal client">
        Read mail, download attachments, search and send plain text. Sending attachments, folder
        management, drafts autosave and push updates are not available yet.
      </Notice>
      <Suspense fallback={<p role="status">Loading…</p>}>
        <MailSearch />
      </Suspense>
      {connection ? (
        <Inbox
          connection={connection}
          onSignOut={() => {
            setConnection(undefined)
          }}
        />
      ) : (
        <SignIn onSignedIn={setConnection} />
      )}
    </main>
  )
}
