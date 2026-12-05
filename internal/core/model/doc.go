// Package model holds the Mail Core's domain types: identifiers, principals,
// credentials, domains, suppressions, messages, events, idempotency records
// and audit events, plus the sentinel errors that cross port boundaries and
// pure validation helpers.
//
// The package depends only on the standard library (and golang.org/x/net/idna
// for internationalized domain names). It performs no I/O and reads no clock:
// callers pass times in.
package model
