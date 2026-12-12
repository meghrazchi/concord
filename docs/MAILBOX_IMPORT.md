# How to move a mailbox to Concord

> Reference: [INBOX.md §8](./INBOX.md#8-migration-from-another-provider) · Related: [INBOX.md §3 (app passwords)](./INBOX.md#app-passwords) · [COMPLIANCE.md](./COMPLIANCE.md)

`concordctl mailbox import` copies a mailbox from Google Workspace, Microsoft 365 or any IMAP server into a Concord mailbox over IMAP. It keeps folders, read/starred/answered/draft flags and the original received dates. It scans every message for malware before it copies it, can be stopped and started again at any point, and keeps below the limits you give it.

## What you need

1. The Concord mailbox exists, its domain has inbound mail enabled, and you have created an **app password** for it ([INBOX.md §3](./INBOX.md#app-passwords)). The importer signs in to Concord with the mailbox address and that app password. Revoke it when the move is done.
2. The source account can use IMAP, with a password the importer can send (see the notes for Google and Microsoft below). OAuth (XOAUTH2) is not supported on the source side: the source needs an app password, or an account password where IMAP allows one.
3. Both servers are reached over TLS (port 993). The importer refuses plaintext. For a test against a local server only, `--insecure-dev` allows plaintext to `localhost`, `127.0.0.1` or `::1` and to nothing else.
4. The Mail Core is reachable over https (`--core-url` or `CONCORD_CORE_URL`). The importer sends each message there to be scanned for malware, signing in with the same mailbox app password ([Virus scan](#virus-scan)).

## Run it

Put each password where only you can read it, then run a dry run first:

```bash
export CONCORD_IMPORT_SOURCE_PASSWORD='the source app password'
export CONCORD_IMPORT_DEST_PASSWORD='the Concord app password'
export CONCORD_CORE_URL='https://core.concord.example'

concordctl mailbox import --dry-run \
  --source-host imap.gmail.com --source-user ana@old.example.org
```

The dry run connects to the source only (it needs neither the Concord password nor the Mail Core, and scans nothing). It lists every folder with where it will go, how many messages are left to copy (each of them will be scanned first), and which messages are over the size limit.

Then the real run:

```bash
concordctl mailbox import \
  --source-host imap.gmail.com --source-user ana@old.example.org \
  --dest-host imap.concord.example --dest-user ana@example.org
```

Passwords are never accepted on the command line. For each account the importer reads, in this order, a file (`--source-password-file`, `--dest-password-file`; the file must not be readable by group or others), the environment variable above, or a prompt when stdin is a terminal. Passwords are not printed or logged.

| Flag | Default | Meaning |
| :--- | :--- | :--- |
| `--source-host`, `--source-user` | required | Source IMAP server (`host` or `host:port`, port 993 by default) and account |
| `--dest-host`, `--dest-user` | required unless `--dry-run` | Concord IMAP server and mailbox address |
| `--core-url` | `CONCORD_CORE_URL` | Mail Core that scans the mail (https); required unless `--dry-run` or `--allow-unscanned` |
| `--allow-unscanned` | off | Copy a message the scan could not check, and list it in the report ([Virus scan](#virus-scan)) |
| `--state` | `<user config dir>/concord/mailbox-import-state.json` | Resume state (mode 0600) |
| `--rate` | 5 | Messages per second; 0 is unlimited |
| `--max-bytes-per-sec` | 0 (unlimited) | Bytes per second |
| `--max-message-bytes` | 26214400 (25 MiB) | Messages above this are skipped and reported; it is Concord's inbound limit |
| `--gmail-labels` | `primary` | `primary` imports a message once; `copy` imports it into every label folder |
| `--restart` | off | Forget the saved progress of this source and start over |
| `--dry-run` | off | List folders and counts, copy nothing |
| `--insecure-dev` | off | Plaintext to localhost only (IMAP, and an http `--core-url`) |

One import runs at a time per mailbox (messages are copied one after another); there is no concurrency setting. Press Ctrl-C to stop: the run ends, the state is saved, and the report is printed.

## Resuming and the final pass

The state file records, per source host, user and folder, the UIDVALIDITY and the last copied UID. Run the same command again and it continues after that message. A message that failed is recorded and retried at the next run.

If the old server renumbers a folder (its UIDVALIDITY changes), the folder starts again from the beginning and every message is looked up in the destination folder by its `Message-ID` before it is copied, so nothing is duplicated. A message without a `Message-ID` cannot be matched and is copied again, which is why a UIDVALIDITY change on a large folder is worth checking in the report.

A typical move:

1. Lower the TTL of the old MX records. Run the import while the old provider still receives mail.
2. Switch MX to Concord.
3. Run the same command once more. It copies only what arrived at the old provider after the first pass.

Use `--restart` only when you want a second complete copy, for example into an empty mailbox: with it the importer no longer knows what it copied before.

Keep the state file for the whole move and use one state file per import. Do not run two imports against one state file at the same time.

## Folders

Folders are matched by role, in this order: the RFC 6154 SPECIAL-USE attribute (`\Sent`, `\Drafts`, `\Trash`, `\Junk`, `\Archive`), then the name. If the Concord mailbox already has a folder with the role, it is used; otherwise the importer creates `Sent`, `Drafts`, `Trash`, `Junk` or `Archive`.

| Source | Name | Goes to |
| :--- | :--- | :--- |
| Gmail | `[Gmail]/Sent Mail`, `[Gmail]/Drafts`, `[Gmail]/Bin` or `Trash`, `[Gmail]/Spam`, `[Gmail]/All Mail` | Sent, Drafts, Trash, Junk, Archive |
| Microsoft 365 | `Sent Items`, `Drafts`, `Deleted Items`, `Junk Email`, `Archive` | Sent, Drafts, Trash, Junk, Archive |
| Dovecot, Cyrus, others | `INBOX.Sent`, `Sent Messages`, `Junk E-mail`, ... | same roles |
| Any | other folders | the same name (the hierarchy delimiter is converted) |

Folders that cannot be selected (`\Noselect`) are skipped and listed in the report.

## Google Workspace and Gmail

- Enable IMAP: Gmail settings, Forwarding and POP/IMAP, Enable IMAP.
- Sign in with an **app password** (Google Account, Security, 2-Step Verification, App passwords). Google has ended plain password sign-in for most accounts, so a Workspace administrator may first have to allow app passwords. OAuth (XOAUTH2) is not supported by the importer.
- Gmail shows a message in every label folder it carries. By default (`--gmail-labels=primary`) each message is imported once, into the first of: INBOX, Sent, Drafts, Trash, Spam, your other labels in name order, and finally All Mail (which becomes Archive and receives only messages that no label imported). With `--gmail-labels=copy` a message is copied into every label folder, and All Mail still only receives what no label imported. The Starred and Important folders are never imported: the star is kept as the `\Flagged` flag on the message itself.
- Messages are matched across labels by `Message-ID`. Messages without one are copied once per folder.
- Google limits IMAP bandwidth per day and number of connections. When it answers with a bandwidth or "too many" error the importer waits (2 s, doubling up to 5 minutes, six tries) and continues; if Google keeps refusing, the run stops and the state is saved. Run it again later, or lower `--rate` and set `--max-bytes-per-sec`.

## Microsoft 365

- IMAP must be enabled for the mailbox (Exchange admin center, Mailbox, Manage email apps; or `Set-CASMailbox -ImapEnabled $true`). The server is `outlook.office365.com`, port 993.
- Basic authentication for IMAP is being retired in Exchange Online. If the tenant no longer allows it, the importer cannot sign in, because it does not support OAuth (XOAUTH2). Ask the tenant administrator to allow it for the migration account, or use an app password where the tenant still offers them.
- Microsoft throttles with `NO ... throttled` or `BYE`; the importer treats both as "wait and retry". Keep `--rate` low (1 to 2) for large mailboxes.
- Microsoft sends no SPECIAL-USE attributes, so the folder names above are what is matched. Localized folder names that are not in the table are imported under their own name.

## Virus scan

Imported mail is appended straight into the mailbox over IMAP, so it does not pass the inbound pipeline ([INBOX.md §4](./INBOX.md#4-inbound-pipeline)): there is no SPF/DKIM/DMARC evaluation or spam scoring, and the mail is not indexed for search by the hook. It does get a malware scan. Before it appends a message, the importer sends it to the Mail Core (`MailScanService.ScanMessage`), which scans it with the same ClamAV the core uses for attachments on the send path. The importer never talks to ClamAV itself.

- **Clean**: the message is appended.
- **Infected**: the message is **not** appended and is never retried. The report lists the folder, the UID and the signature name, and the state file records the same, so the next run does not scan it again. The message stays in the old mailbox; deal with it there. It does not make the run fail (exit code 0 when nothing else failed).
- **Scan unavailable** (the core or ClamAV cannot be reached, the core is a version without the scan, or it refuses the app password): the importer **fails closed**. It stops before copying that message, prints `virus scan unavailable` with the reason, saves its state and exits with code 1. Run it again when the scan works; it continues from the same message. A scan the core rate-limits is retried after a pause, like the old server's throttling.
- **`--allow-unscanned`** accepts the risk: a message the scan could not check is copied anyway. The report then marks each one (`UNSCANNED, copied anyway: UID n`) and ends with a `WARNING` line with the count. With no core URL at all, this flag copies everything unscanned and the importer says so. An infected verdict still skips the message.
- **Limits.** The core scans up to 25 MiB per message (the same cap as the import), and allows each mailbox 600 scans per minute and each organization 3000 (`CONCORD_IMPORT_SCAN_MAILBOX_PER_MINUTE`, `CONCORD_IMPORT_SCAN_ORG_PER_MINUTE`); the default `--rate` of 5 messages per second stays far below. The core counts outcomes (`concord_mail_scan_total`) and writes an audit event `mailbox.import_infected` for each infected finding, never the message or its subject. The mailbox app password is sent to the core, which is why the core URL must be https.

What the scan does not do: it does not judge spam or phishing, and it cannot see inside what ClamAV does not unpack. Mail from a source you do not trust is still better left behind.

## Reading the report

```text
Import report
  INBOX -> INBOX: 1200 copied, 0 duplicates, 1 too large, 1 infected, 0 failed
    too large: UID 311 (31.2 MiB)
    INFECTED, not copied: UID 502 (Win.Test.EICAR_HDB-1)
  [Gmail]/Sent Mail -> Sent: 340 copied, 0 duplicates, 0 too large, 0 infected, 2 failed
    failed: UID 17: append: NO [OVERQUOTA] ...
Total: 1540 copied (2.1 GiB), 0 skipped as duplicates, 1 too large, 1 infected (not copied), 2 failed
```

- **copied**: appended to the Concord mailbox.
- **duplicates**: already in the destination (after a UIDVALIDITY change or a crash) or already imported from another Gmail label.
- **too large**: above `--max-message-bytes`; skipped, not retried. Move these by hand.
- **infected**: the malware scan found a threat; skipped, not retried ([Virus scan](#virus-scan)).
- **failed**: could not be copied; they are retried at the next run. The exit code is 1 if anything failed, or the run stopped early; skipped (too large, infected) and duplicate messages are not failures.

## Troubleshooting

| Symptom | Likely cause |
| :--- | :--- |
| `sign in to ...: NO [AUTHENTICATIONFAILED]` | Wrong password, no app password, or IMAP not enabled on the source |
| `TLS handshake ... certificate` | The server certificate does not match the host name; use the host in the certificate |
| `[OVERQUOTA]` on append | The Concord mailbox quota is full; raise it ([INBOX.md §2](./INBOX.md#2-mailboxes-and-aliases)) and run again |
| The run stops with "wait interrupted" or a throttling error | The source kept throttling; run again later with a lower `--rate` |
| `unsupported state version` | The state file was written by a newer concordctl |
| `virus scan unavailable` | The core or ClamAV is down, `--core-url` is wrong, the core is too old to scan, or the app password is refused; fix it and run again, or pass `--allow-unscanned` |
| `CONCORD_CORE_URL ... must be the Mail Core's http(s) URL` / `must be https` | Give the core's https URL; `--insecure-dev` allows http to localhost only |
