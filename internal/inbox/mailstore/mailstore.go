// Package mailstore is the port concord-inbox drives the mail server
// through (ADR-002): the principals (domains, accounts, lists) Stalwart
// serves. The reconciler compares the Mail Core's desired state with List
// and converges with Create, Update and Delete. Drivers: Memory (tests,
// local development) and the Stalwart management API (package stalwart).
//
// Concord marks every principal it manages with a description starting
// with Marker (and carrying the digest of the account's secrets). List returns only marked principals, and the reconciler
// never touches anything else on the server (an operator's own accounts,
// the administrator).
package mailstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"
)

// Marker starts the description of every principal Concord manages; the
// rest is the reference of the Concord object ("mbx_...", "als_...",
// "dom_...", or "routes:<domain>").
const Marker = "concord-managed:"

// Kind is a principal type.
type Kind string

// Principal kinds, in dependency order: lists reference accounts, which
// reference domains.
const (
	KindDomain  Kind = "domain"
	KindAccount Kind = "account"
	KindList    Kind = "list"
)

// Kinds lists every kind in dependency order.
var Kinds = []Kind{KindDomain, KindAccount, KindList}

// Errors a driver maps the server's failures to. Callers classify with
// errors.Is; driver errors never contain server response text.
var (
	// ErrNotFound: the principal does not exist.
	ErrNotFound = errors.New("mailstore: not found")
	// ErrConflict: the name or an address is held by another principal.
	ErrConflict = errors.New("mailstore: conflict")
	// ErrRejected: the server refused the principal as invalid.
	ErrRejected = errors.New("mailstore: rejected")
	// ErrUnavailable: the server could not be reached, timed out, failed
	// or refused the credentials.
	ErrUnavailable = errors.New("mailstore: unavailable")
)

// Class returns the failure class of err: "not_found", "conflict",
// "rejected" or "unavailable" (the default).
func Class(err error) string {
	switch {
	case errors.Is(err, ErrNotFound):
		return "not_found"
	case errors.Is(err, ErrConflict):
		return "conflict"
	case errors.Is(err, ErrRejected):
		return "rejected"
	default:
		return "unavailable"
	}
}

// Principal is one managed principal.
type Principal struct {
	// Kind is the principal type.
	Kind Kind
	// Name is the unique name: the domain name, the mailbox address, or
	// "concord-alias-<als id>" / "concord-routes-<domain>" for lists.
	Name string
	// Ref is the reference after Marker in the description.
	Ref string
	// OrgID is the organization owning an account ("org_..."); empty for
	// other kinds and for an account stored before the field existed (the
	// next pass stamps it). It is what lets the reconciler erase a deleted
	// mailbox from the search index without asking the core, which no longer
	// knows the mailbox.
	OrgID string
	// PendingErase marks the tombstone of a deleted mailbox: an inert
	// account (no login, secrets or addresses, in no list) kept only until
	// the mailbox's search documents are erased, after which it is deleted.
	PendingErase bool
	// Emails are the addresses the principal receives ("@domain" is the
	// domain's catch-all).
	Emails []string
	// QuotaBytes is an account's quota (0 for other kinds).
	QuotaBytes int64
	// Members are the account names a list delivers to.
	Members []string
	// Login reports whether an account may log in.
	Login bool
	// Secrets are the password verifiers of an account, in the form the
	// server stores them: "$app$<app password id>$<Argon2id PHC hash>" for
	// each active app password (the server verifies a login against each).
	// They are secrets: never logged. A server does not list them back, so
	// a listed principal has no Secrets, only SecretsDigest.
	Secrets []string
	// Shares are the mailboxes that may open an account's mail (shared
	// mailboxes), with their rights. The server holds them as folder access
	// the driver cannot read back, so a listed principal has no Shares, only
	// SharesDigest. A Sharer applies them (see Sharer).
	Shares []Share
	// SharesDigest identifies the set of Shares the way SecretsDigest does
	// for Secrets: Normalize derives it, the driver stores it with the
	// principal and List returns it. The reconciler records it only after
	// the Sharer applied the set, so a failed apply is retried.
	SharesDigest string
	// SecretsDigest identifies the set of Secrets (a digest of the sorted
	// verifiers), so the reconciler can tell that the server holds the
	// current set without reading the verifiers back. Normalize derives it
	// from Secrets; a driver stores it with the principal and returns it
	// from List.
	SecretsDigest string
}

// Share lets one account open another's mail.
type Share struct {
	// Grantee is the address of the account that may open the mail.
	Grantee string
	// Write reports whether the grantee may also change mail (mark, move,
	// copy in, delete); false is read only.
	Write bool
}

// Key identifies a principal across kinds.
type Key struct {
	Kind Kind
	Name string
}

// Key returns p's key.
func (p *Principal) Key() Key { return Key{Kind: p.Kind, Name: p.Name} }

// Normalize sorts and de-duplicates the sets of p and lower-cases names,
// so two principals compare with Equal regardless of order. It derives
// SecretsDigest from Secrets (a principal without Secrets keeps the digest
// it has, which is how a listed principal carries it).
func (p *Principal) Normalize() {
	p.Name = strings.ToLower(p.Name)
	p.Emails = normSet(p.Emails)
	p.Members = normSet(p.Members)
	if len(p.Secrets) > 0 {
		p.Secrets = slices.Compact(slices.Sorted(slices.Values(p.Secrets)))
		p.SecretsDigest = secretsDigest(p.Secrets)
	}
	if len(p.Shares) > 0 {
		p.Shares = normShares(p.Shares)
		p.SharesDigest = sharesDigest(p.Shares)
	}
}

// normShares lower-cases the grantees, sorts the shares by grantee and keeps
// one per grantee (the one that writes wins, so a duplicate never narrows
// access the core granted).
func normShares(in []Share) []Share {
	out := make([]Share, 0, len(in))
	for _, s := range in {
		s.Grantee = strings.ToLower(s.Grantee)
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b Share) int {
		if c := strings.Compare(a.Grantee, b.Grantee); c != 0 {
			return c
		}
		if a.Write == b.Write {
			return 0
		}
		if a.Write {
			return -1
		}
		return 1
	})
	return slices.CompactFunc(out, func(a, b Share) bool { return a.Grantee == b.Grantee })
}

// sharesDigest returns the digest of a normalized set of shares.
func sharesDigest(sorted []Share) string {
	lines := make([]string, len(sorted))
	for i, s := range sorted {
		lines[i] = s.Grantee + "|" + strconv.FormatBool(s.Write)
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])[:digestLen]
}

// digestLen is the number of hex characters kept of a secrets digest.
const digestLen = 24

// secretsDigest returns the digest of a sorted set of secrets.
func secretsDigest(sorted []string) string {
	sum := sha256.Sum256([]byte(strings.Join(sorted, "\n")))
	return hex.EncodeToString(sum[:])[:digestLen]
}

func normSet(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		out = append(out, strings.ToLower(s))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Equal reports whether p and o are the same state (both normalized).
func (p *Principal) Equal(o *Principal) bool {
	return p.Kind == o.Kind && p.Name == o.Name && p.Ref == o.Ref && p.OrgID == o.OrgID && p.PendingErase == o.PendingErase && slices.Equal(p.Emails, o.Emails) &&
		p.QuotaBytes == o.QuotaBytes && slices.Equal(p.Members, o.Members) && p.Login == o.Login &&
		p.SecretsDigest == o.SecretsDigest && p.SharesDigest == o.SharesDigest
}

// Store is the mail server port.
type Store interface {
	// List returns every managed principal (normalized).
	List(ctx context.Context) ([]Principal, error)
	// Create creates p. Errors: ErrConflict when the name or an address
	// exists; ErrRejected; ErrUnavailable.
	Create(ctx context.Context, p Principal) error
	// Update replaces the emails, quota, members, login and reference of
	// the principal named p.Name. Errors: ErrNotFound; ErrConflict;
	// ErrRejected; ErrUnavailable.
	Update(ctx context.Context, p Principal) error
	// Delete deletes a managed principal. Errors: ErrNotFound;
	// ErrUnavailable.
	Delete(ctx context.Context, kind Kind, name string) error
}
