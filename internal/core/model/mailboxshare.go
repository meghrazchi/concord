package model

import (
	"fmt"
	"time"
)

// MaxSharesPerMailbox bounds the grants one shared mailbox can have: a
// mailbox is shared with a team, and the mail server keeps an access list
// on every folder of it.
const MaxSharesPerMailbox = 50

// MaxSharesPerGrantee bounds the mailboxes one mailbox can be granted
// access to; the webmail session lists them all.
const MaxSharesPerGrantee = 50

// ShareRights is what a grantee may do in a shared mailbox. The set is small
// on purpose: reading, and reading with changing the mail already there.
// Sending as the shared mailbox is not a right: the relay lets a mailbox
// send only as itself and its aliases (docs/SMTP.md section 9).
type ShareRights string

// The rights of a share.
const (
	// ShareRead lets the grantee read the shared mailbox's mail.
	ShareRead ShareRights = "read"
	// ShareReadWrite lets the grantee also mark, move, copy in and delete
	// mail. It never lets the grantee create, rename or delete folders, or
	// send.
	ShareReadWrite ShareRights = "read_write"
)

// Valid reports whether r is one of the defined rights.
func (r ShareRights) Valid() bool { return r == ShareRead || r == ShareReadWrite }

// Writes reports whether the rights allow changing mail.
func (r ShareRights) Writes() bool { return r == ShareReadWrite }

// ParseShareRights parses the wire form of rights.
func ParseShareRights(s string) (ShareRights, error) {
	if r := ShareRights(s); r.Valid() {
		return r, nil
	}
	return "", Invalid("rights", "must be read or read_write")
}

// MailboxShare grants one mailbox (the grantee) access to another (the
// shared mailbox) of the same organization and domain.
type MailboxShare struct {
	// OrgID is the owning organization.
	OrgID OrgID
	// DomainID is the domain both mailboxes belong to.
	DomainID DomainID
	// MailboxID is the shared mailbox: the one whose mail is opened.
	MailboxID MailboxID
	// GranteeMailboxID is the mailbox that may open it.
	GranteeMailboxID MailboxID
	// Rights is what the grantee may do.
	Rights ShareRights
	// CreatedAt is when the grant was made or last changed.
	CreatedAt time.Time
}

// CheckMailboxShare validates share for orgID.
func CheckMailboxShare(orgID OrgID, share *MailboxShare) error {
	switch {
	case orgID == "" || share.OrgID != orgID:
		return Invalid("share", "org_id must match the tenant")
	case share.DomainID == "" || share.MailboxID == "" || share.GranteeMailboxID == "":
		return Invalid("share", "domain_id, mailbox_id and grantee_mailbox_id are required")
	case share.MailboxID == share.GranteeMailboxID:
		return Invalid("grantee_mailbox_id", "a mailbox cannot be shared with itself")
	case !share.Rights.Valid():
		return Invalid("rights", fmt.Sprintf("must be %s or %s", ShareRead, ShareReadWrite))
	case share.CreatedAt.IsZero():
		return Invalid("created_at", "must be set")
	}
	return nil
}
