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
//
// Connection limits: a global cap and a per-client-IP cap at accept (421),
// a deadline and a command budget before AUTH (421), and a per-credential
// cap on authenticated connections (454). The per-IP limits, the AUTH
// lockout and the logs see the client address: the TCP peer, or, for a peer
// in Options.ProxyTrustedCIDRs (CONCORD_SMTP_PROXY_TRUSTED_CIDRS), the
// source of the PROXY protocol v1/v2 header that peer must send (proxy.go).
// Peers outside those prefixes are never parsed as PROXY, so a client cannot
// choose its own address. Without either, behind source NAT every client
// shares one address and one bad client locks out the rest.
//
// Known limit of the smuggling defense: go-smtp removes the leading dot of
// a DATA line before the line scanner sees the bytes, and drops the CR of a
// ".\r" that is not followed by LF. Such a sequence never ends DATA here
// and nothing after it runs as a command, but the message can reach the
// core with a line holding a single dot. Delivery downstream is safe only
// because the core's outbound relay dot-stuffs every line (RFC 5321
// §4.5.2); that is a contract of the send path.
//
// BDAT: go-smtp runs Data for BDAT on a goroutine of its own and is not safe
// when such a transfer is abandoned (RSET or a failed chunk), so the server
// closes the connection with 421 instead of starting another transaction
// on it.
package smtpd
