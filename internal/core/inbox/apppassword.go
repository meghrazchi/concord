package inbox

import (
	"context"
	"encoding/base32"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/credential"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Idempotency operation and audit actions of app passwords.
const (
	OperationCreateAppPassword = "inbox.app_password_create" //nolint:gosec // G101: an operation name, not a credential
	ActionAppPasswordCreate    = "inbox.app_password_create" //nolint:gosec // G101: an audit action, not a credential
	ActionAppPasswordRevoke    = "inbox.app_password_revoke" //nolint:gosec // G101: an audit action, not a credential

	// appPasswordRandomBytes is the randomness of a secret: 23 bytes encode
	// to 37 base32 characters, of which the first AppPasswordLen are used
	// (180 bits; 140 bits after the 8-character lookup prefix).
	appPasswordRandomBytes = 23
	// maxKeyIDCollisions is how often a create retries with a new secret when
	// the 40-bit lookup prefix collides within the mailbox.
	maxKeyIDCollisions = 3
)

var secretEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// newAppPasswordSecret returns a new secret: AppPasswordLen characters of
// the lower-case base32 alphabet (a-z, 2-7), easy to type and to read out,
// from r.
func newAppPasswordSecret(r io.Reader) (string, error) {
	var raw [appPasswordRandomBytes]byte
	if _, err := io.ReadFull(r, raw[:]); err != nil {
		return "", fmt.Errorf("inbox: generating the app password: %w", err)
	}
	return strings.ToLower(secretEncoding.EncodeToString(raw[:]))[:model.AppPasswordLen], nil
}

// mailbox resolves a mailbox of a domain of p's organization.
func (s *Service) mailbox(ctx context.Context, p model.Principal, rawDomainID, rawMailboxID string) (model.Mailbox, error) {
	domain, err := s.domain(ctx, p, rawDomainID)
	if err != nil {
		return model.Mailbox{}, err
	}
	id, err := model.ParseMailboxID(strings.TrimSpace(rawMailboxID))
	if err != nil {
		return model.Mailbox{}, fmt.Errorf("inbox: %w", err)
	}
	m, err := s.d.Inbox.GetMailbox(ctx, p.OrgID, domain.ID, id)
	if err != nil {
		return model.Mailbox{}, fmt.Errorf("inbox: get mailbox: %w", err)
	}
	return m, nil
}

// CreateAppPasswordInput describes an app password.
type CreateAppPasswordInput struct {
	// DomainID is the domain of the mailbox.
	DomainID string
	// MailboxID is the mailbox.
	MailboxID string
	// Label is the device name, 1-64 characters.
	Label string
	// IdempotencyKey makes retries return the same app password and secret.
	IdempotencyKey string
}

// CreatedAppPassword is a new app password with its secret, shown once.
type CreatedAppPassword struct {
	// AppPassword is the stored app password (its hash is cleared).
	AppPassword model.AppPassword
	// Secret is what the mail client uses as the password.
	Secret string
}

// CreateAppPassword creates an app password of a mailbox
// (inbox:credential). The secret is generated here, returned once (and in
// an idempotent replay of the same request, sealed in the idempotency
// record) and stored only as an Argon2id hash. A mailbox has at most
// model.MaxAppPasswordsPerMailbox active ones (QUOTA_EXCEEDED).
func (s *Service) CreateAppPassword(ctx context.Context, principal model.Principal, in CreateAppPasswordInput) (CreatedAppPassword, error) {
	if err := requireScope(principal, model.ScopeInboxCredential); err != nil {
		return CreatedAppPassword{}, err
	}
	if err := validateKey(in.IdempotencyKey); err != nil {
		return CreatedAppPassword{}, err
	}
	deviceLabel, err := model.CanonicalDeviceLabel(in.Label)
	if err != nil {
		return CreatedAppPassword{}, err //nolint:wrapcheck // a validation error
	}
	mailbox, err := s.mailbox(ctx, principal, in.DomainID, in.MailboxID)
	if err != nil {
		return CreatedAppPassword{}, err
	}
	var created CreatedAppPassword
	out, err := s.once.Run(ctx, principal.OrgID, OperationCreateAppPassword, in.IdempotencyKey,
		audit.RequestHash(principal.ActorID(), string(mailbox.ID), deviceLabel),
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			var sealed []byte
			var err error
			if created, sealed, err = s.createAppPasswordInTx(ctx, tx, principal, mailbox.ID, deviceLabel); err != nil {
				return "", nil, err
			}
			return string(created.AppPassword.ID), sealed, nil
		})
	if err != nil {
		return CreatedAppPassword{}, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if !out.Replayed {
		return created, nil
	}
	apw, err := s.d.Inbox.GetAppPassword(ctx, principal.OrgID, mailbox.ID, model.AppPasswordID(out.ResourceID))
	if err != nil {
		return CreatedAppPassword{}, fmt.Errorf("inbox: replay: %w", err)
	}
	secret, err := s.d.Keys.Decrypt(ctx, out.Response, model.AppPasswordSecretAAD(principal.OrgID, apw.ID))
	if err != nil {
		return CreatedAppPassword{}, fmt.Errorf("inbox: opening the app password: %w", err)
	}
	return CreatedAppPassword{AppPassword: withoutHash(apw), Secret: string(secret)}, nil
}

func (s *Service) createAppPasswordInTx(ctx context.Context, tx ports.Stores, principal model.Principal, mailboxID model.MailboxID, label string,
) (CreatedAppPassword, []byte, error) {
	// The lock makes the count below stay true until this transaction ends,
	// so concurrent creates cannot exceed the cap.
	if err := tx.Inbox.LockMailboxAppPasswords(ctx, principal.OrgID, mailboxID); err != nil {
		return CreatedAppPassword{}, nil, fmt.Errorf("inbox: lock mailbox: %w", err)
	}
	n, err := tx.Inbox.CountActiveAppPasswords(ctx, principal.OrgID, mailboxID)
	if err != nil {
		return CreatedAppPassword{}, nil, fmt.Errorf("inbox: count app passwords: %w", err)
	}
	if n >= model.MaxAppPasswordsPerMailbox {
		return CreatedAppPassword{}, nil, &model.RejectionError{
			Reason: reason.QuotaExceeded, Message: "a mailbox has at most 20 active app passwords; revoke one first",
		}
	}
	for range maxKeyIDCollisions {
		secret, err := newAppPasswordSecret(s.random)
		if err != nil {
			return CreatedAppPassword{}, nil, err
		}
		u, err := s.d.IDs.NewUUID()
		if err != nil {
			return CreatedAppPassword{}, nil, fmt.Errorf("inbox: new id: %w", err)
		}
		hash, err := credential.HashSecret([]byte(secret), credential.DefaultParams)
		if err != nil {
			return CreatedAppPassword{}, nil, fmt.Errorf("inbox: hashing the app password: %w", err)
		}
		apw := model.AppPassword{
			ID: model.NewAppPasswordID(u), OrgID: principal.OrgID, MailboxID: mailboxID, Label: label,
			KeyID: secret[:model.AppPasswordKeyIDLen], SecretHash: hash, CreatedAt: s.now(),
		}
		if err := tx.Inbox.CreateAppPassword(ctx, principal.OrgID, apw); err != nil {
			if errors.Is(err, model.ErrConflict) {
				continue // the lookup prefix collided: draw another secret
			}
			return CreatedAppPassword{}, nil, fmt.Errorf("inbox: create app password: %w", err)
		}
		sealed, err := s.d.Keys.Encrypt(ctx, []byte(secret), model.AppPasswordSecretAAD(principal.OrgID, apw.ID))
		if err != nil {
			return CreatedAppPassword{}, nil, fmt.Errorf("inbox: sealing the app password: %w", err)
		}
		if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionAppPasswordCreate}); err != nil {
			return CreatedAppPassword{}, nil, err //nolint:wrapcheck // audit errors are already wrapped
		}
		return CreatedAppPassword{AppPassword: withoutHash(apw), Secret: secret}, sealed, nil
	}
	return CreatedAppPassword{}, nil, fmt.Errorf("inbox: no free app password prefix: %w", model.ErrUnavailable)
}

// withoutHash clears the hash: only authentication and the inbox sync read
// it.
func withoutHash(a model.AppPassword) model.AppPassword {
	a.SecretHash = ""
	return a
}

// ListAppPasswords lists a mailbox's app passwords, revoked ones included,
// newest first (inbox:read). Neither secrets nor hashes are returned.
func (s *Service) ListAppPasswords(ctx context.Context, principal model.Principal, rawDomainID, rawMailboxID string, page model.PageRequest) (model.Page[model.AppPassword], error) {
	if err := requireScope(principal, model.ScopeInboxRead); err != nil {
		return model.Page[model.AppPassword]{}, err
	}
	mailbox, err := s.mailbox(ctx, principal, rawDomainID, rawMailboxID)
	if err != nil {
		return model.Page[model.AppPassword]{}, err
	}
	res, err := s.d.Inbox.ListAppPasswords(ctx, principal.OrgID, mailbox.ID, page)
	if err != nil {
		return model.Page[model.AppPassword]{}, fmt.Errorf("inbox: list app passwords: %w", err)
	}
	for i := range res.Items {
		res.Items[i] = withoutHash(res.Items[i])
	}
	return res, nil
}

// RevokeAppPassword revokes an app password (inbox:credential). The mail
// server stops accepting it at the next reconcile, concord-smtp at once
// (every login verifies the stored hash; nothing is cached). Revoking a revoked one succeeds and changes
// nothing.
func (s *Service) RevokeAppPassword(ctx context.Context, principal model.Principal, rawDomainID, rawMailboxID, rawID, key string) (model.AppPassword, error) {
	if err := requireScope(principal, model.ScopeInboxCredential); err != nil {
		return model.AppPassword{}, err
	}
	if err := validateKey(key); err != nil {
		return model.AppPassword{}, err
	}
	mailbox, err := s.mailbox(ctx, principal, rawDomainID, rawMailboxID)
	if err != nil {
		return model.AppPassword{}, err
	}
	id, err := model.ParseAppPasswordID(strings.TrimSpace(rawID))
	if err != nil {
		return model.AppPassword{}, fmt.Errorf("inbox: %w", err)
	}
	var revoked model.AppPassword
	err = s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error {
		before, err := tx.Inbox.GetAppPassword(ctx, principal.OrgID, mailbox.ID, id)
		if err != nil {
			return fmt.Errorf("inbox: get app password: %w", err)
		}
		if revoked, err = tx.Inbox.RevokeAppPassword(ctx, principal.OrgID, mailbox.ID, id, s.now()); err != nil {
			return fmt.Errorf("inbox: revoke app password: %w", err)
		}
		if before.Revoked() {
			return nil
		}
		_, err = s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionAppPasswordRevoke})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if err != nil {
		return model.AppPassword{}, err //nolint:wrapcheck // errors are wrapped inside
	}
	return withoutHash(revoked), nil
}
