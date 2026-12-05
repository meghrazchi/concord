// Package smtpd is concord-smtp's authenticated submission server (RFC 6409,
// ADR-015, docs/SMTP.md). It listens on 587 (STARTTLS required before AUTH)
// and 465 (implicit TLS), authenticates concord_smtp_ keys through the Mail
// Core's CredentialService, and streams DATA to MessageService.SubmitMessage
// as a client stream: an envelope frame followed by chunks of at most 1 MiB.
//
// The package is a thin adapter: every policy decision (sender domain,
// suppression, quota, scanning) is made by the Mail Core, and core reason
// codes are translated to SMTP replies (ReplyFor). It never imports
// internal/core. Its own protections are transport-level: TLS 1.2+, AUTH only
// after TLS, a per-IP brute-force lockout, bounded line, message, recipient
// and connection counts, I/O timeouts, and rejection of bare CR or LF in DATA
// (SMTP smuggling defense).
package smtpd
