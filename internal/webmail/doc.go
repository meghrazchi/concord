// Package webmail holds the pure rules of the JMAP proxy that concord-api
// serves to webmail clients (docs/INBOX.md section 6): what a client may ask
// Stalwart for, and what Stalwart's session resource is rewritten to.
//
// It does no I/O. internal/httpapi authenticates the mailbox through the
// Mail Core and forwards what this package lets through; nothing here decides
// who may open a mailbox (the core does, ADR-013), it only keeps a request
// that the core authorized for one mailbox from touching another account or
// a part of Stalwart the webmail must not reach.
package webmail
