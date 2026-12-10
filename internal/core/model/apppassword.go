package model

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// App password limits (docs/INBOX.md, "App passwords").
const (
	// MaxAppPasswordsPerMailbox bounds the active app passwords of one
	// mailbox: a person has a handful of devices, and the mail server
	// verifies a login against every one of them.
	MaxAppPasswordsPerMailbox = 20
	// MaxDeviceLabelLen bounds a label (a device name) in characters.
	MaxDeviceLabelLen = 64
	// AppPasswordKeyIDLen is the length of the lookup prefix of a secret.
	AppPasswordKeyIDLen = 8
	// AppPasswordLen is the length of a secret as typed into a mail client.
	AppPasswordLen = 36
)

// AppPassword is a per-device credential of one mailbox for IMAP, POP3 and
// SMTP clients. Only the Argon2id hash of the secret is stored.
type AppPassword struct {
	// ID is the app password ID.
	ID AppPasswordID
	// OrgID is the owning organization.
	OrgID OrgID
	// MailboxID is the mailbox it opens.
	MailboxID MailboxID
	// Label is the user-chosen device name.
	Label string
	// KeyID is the first AppPasswordKeyIDLen characters of the secret. It
	// finds the row at authentication, so one hash is verified, not all.
	KeyID string
	// SecretHash is the Argon2id PHC string of the whole secret. It is only
	// ever read by the core's authentication and by the inbox service.
	SecretHash string
	// CreatedAt is the creation time.
	CreatedAt time.Time
	// LastUsedAt is the time of a recent SMTP authentication (throttled);
	// zero when never used there.
	LastUsedAt time.Time
	// RevokedAt is the revocation time; zero while the password is active.
	RevokedAt time.Time
}

// AppPasswordSecretAAD binds a sealed app password secret (kept only to
// replay an idempotent create) to its organization and app password.
func AppPasswordSecretAAD(orgID OrgID, id AppPasswordID) []byte {
	return []byte("app_password.secret|" + string(orgID) + "|" + string(id))
}

// Revoked reports whether the app password was revoked.
func (a *AppPassword) Revoked() bool { return !a.RevokedAt.IsZero() }

// CanonicalDeviceLabel trims label and validates it: 1 to
// MaxDeviceLabelLen printable characters.
func CanonicalDeviceLabel(label string) (string, error) {
	label = strings.TrimSpace(label)
	switch {
	case label == "":
		return "", Invalid("label", "is required")
	case !utf8.ValidString(label) || utf8.RuneCountInString(label) > MaxDeviceLabelLen:
		return "", Invalid("label", "must be at most 64 characters")
	}
	for _, r := range label {
		if !unicode.IsPrint(r) {
			return "", Invalid("label", "must not contain control characters")
		}
	}
	return label, nil
}

// ValidAppPasswordKeyID reports whether s is a well-formed secret prefix:
// AppPasswordKeyIDLen characters of the lower-case base32 alphabet.
func ValidAppPasswordKeyID(s string) bool {
	return len(s) == AppPasswordKeyIDLen && isLowerBase32(s)
}

// ValidAppPasswordSecret reports whether s has the shape of a secret.
func ValidAppPasswordSecret(s string) bool {
	return len(s) == AppPasswordLen && isLowerBase32(s)
}

func isLowerBase32(s string) bool {
	for i := range len(s) {
		if c := s[i]; (c < 'a' || c > 'z') && (c < '2' || c > '7') {
			return false
		}
	}
	return true
}

// CheckAppPassword validates apw for orgID.
func CheckAppPassword(orgID OrgID, apw *AppPassword) error {
	switch {
	case orgID == "" || apw.OrgID != orgID || apw.ID == "" || apw.MailboxID == "":
		return Invalid("app_password", "id and mailbox_id are required and org_id must match the tenant")
	case !ValidAppPasswordKeyID(apw.KeyID):
		return Invalid("key_id", "must be 8 characters of apw-z2-7")
	case apw.SecretHash == "":
		return Invalid("secret_hash", "is required")
	case apw.CreatedAt.IsZero():
		return Invalid("created_at", "must be set")
	}
	if _, err := CanonicalDeviceLabel(apw.Label); err != nil {
		return err
	}
	return nil
}
