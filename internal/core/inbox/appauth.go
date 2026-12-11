package inbox

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/meghrazchi/concord/internal/core/credential"
	"github.com/meghrazchi/concord/internal/core/model"
)

// appTouchInterval is the least time between two LastUsedAt writes of one
// app password.
const appTouchInterval = 5 * time.Minute

// appTouchTrackedMax bounds the touch throttle's memory.
const appTouchTrackedMax = 10_000

// appAuth is the state of app password authentication: the touch throttle
// (by app password ID, which is not a secret) and the dummy hash. There is
// no cache of successful logins: SMTP AUTH happens once per session, every
// login verifies the Argon2id hash, and the lockout and per-IP limits of
// concord-smtp bound the cost. A revocation therefore applies at once.
type appAuth struct {
	mu      sync.Mutex
	touched map[model.AppPasswordID]time.Time

	dummyOnce sync.Once
	dummyHash string
}

func newAppAuth() *appAuth {
	return &appAuth{touched: map[model.AppPasswordID]time.Time{}}
}

// touchDue reports whether LastUsedAt of id should be written at now and,
// if so, records it.
func (a *appAuth) touchDue(id model.AppPasswordID, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if last, ok := a.touched[id]; ok && now.Sub(last) < appTouchInterval {
		return false
	}
	if len(a.touched) >= appTouchTrackedMax {
		clear(a.touched)
	}
	a.touched[id] = now
	return true
}

// AuthenticateAppPassword resolves a mailbox address and an app password to
// the principal of an SMTP session of that mailbox: the organization's
// scope send:tx and the mailbox, which the policy BindingGate restricts to
// its own address and the aliases that deliver to it.
//
// A malformed secret, an unknown address, an inactive mailbox, an unknown,
// wrong or revoked app password are all model.ErrUnauthenticated, with the
// same verification work (an unknown lookup verifies a dummy hash).
// model.ErrUnavailable when the store cannot be reached. LastUsedAt is
// written at most once per appTouchInterval.
func (s *Service) AuthenticateAppPassword(ctx context.Context, rawAddress, secret string) (model.Principal, error) {
	now := s.d.Clock.Now()
	mailbox, domainName, ok, err := s.activeMailbox(ctx, rawAddress)
	if err != nil {
		return model.Principal{}, err
	}
	if !ok || !model.ValidAppPasswordSecret(secret) {
		return model.Principal{}, s.refuse(secret)
	}
	apw, err := s.d.Inbox.GetAppPasswordByKeyID(ctx, mailbox.OrgID, mailbox.ID, secret[:model.AppPasswordKeyIDLen])
	if errors.Is(err, model.ErrNotFound) {
		return model.Principal{}, s.refuse(secret)
	}
	if err != nil {
		return model.Principal{}, fmt.Errorf("inbox: app password lookup: %w", model.ErrUnavailable)
	}
	match, err := credential.VerifySecret(apw.SecretHash, []byte(secret))
	if err != nil || !match || apw.Revoked() {
		return model.Principal{}, model.ErrUnauthenticated
	}
	if err := s.requireUsableOrganization(ctx, mailbox.OrgID); err != nil {
		return model.Principal{}, err
	}
	p := model.Principal{
		OrgID: mailbox.OrgID, Kind: model.CredentialMailbox, Scopes: []model.Scope{model.ScopeSendTx},
		DeviceCredentialID: apw.ID, MailboxID: mailbox.ID, MailboxAddress: address(mailbox.LocalPart, domainName),
	}
	s.touchAppPassword(ctx, p.OrgID, apw.ID, now)
	return p, nil
}

// requireUsableOrganization refuses the app password of an organization that
// is suspended or has a pending deletion, like any other password that does
// not work. It runs after the secret verified, so it tells nothing to
// someone who does not hold it. Nothing is cached here: every login reads
// the store, so a lock applies to the next login at once.
func (s *Service) requireUsableOrganization(ctx context.Context, orgID model.OrgID) error {
	org, err := s.d.Organizations.GetOrganization(ctx, orgID)
	if errors.Is(err, model.ErrNotFound) {
		return model.ErrUnauthenticated
	}
	if err != nil {
		return fmt.Errorf("inbox: app password organization: %w", model.ErrUnavailable)
	}
	if org.Locked() {
		return model.ErrUnauthenticated
	}
	return nil
}

// activeMailbox finds the active mailbox of an address of a domain with
// inbound mail enabled. ok is false for an address that is no such mailbox.
func (s *Service) activeMailbox(ctx context.Context, rawAddress string) (mailbox model.Mailbox, domainName string, ok bool, err error) {
	local, domainName, parsed := parseRecipient(rawAddress)
	if !parsed {
		return model.Mailbox{}, "", false, nil
	}
	domain, err := s.d.Domains.LookupDomainByName(ctx, domainName)
	if errors.Is(err, model.ErrNotFound) {
		return model.Mailbox{}, "", false, nil
	}
	if err != nil {
		return model.Mailbox{}, "", false, fmt.Errorf("inbox: app password domain: %w", model.ErrUnavailable)
	}
	mailbox, err = s.d.Inbox.GetMailboxByLocalPart(ctx, domain.OrgID, domain.ID, local)
	if errors.Is(err, model.ErrNotFound) || (err == nil && !mailbox.Active) {
		return model.Mailbox{}, "", false, nil
	}
	if err != nil {
		return model.Mailbox{}, "", false, fmt.Errorf("inbox: app password mailbox: %w", model.ErrUnavailable)
	}
	return mailbox, domain.Name, true, nil
}

// refuse spends the cost of a verification, so unknown addresses and
// prefixes are not faster than wrong secrets, and returns the refusal.
func (s *Service) refuse(secret string) error {
	s.auth.dummyOnce.Do(func() {
		filler, err := newAppPasswordSecret(s.random)
		if err == nil {
			s.auth.dummyHash, err = credential.HashSecret([]byte(filler), credential.DefaultParams)
		}
		if err != nil && s.d.Logger != nil {
			s.d.Logger.Error("app password dummy hash unavailable")
		}
	})
	if _, err := credential.VerifySecret(s.auth.dummyHash, []byte(secret)); err != nil && s.d.Logger != nil {
		s.d.Logger.Error("app password dummy hash is malformed")
	}
	return model.ErrUnauthenticated
}

// touchErrorClass names why a touch failed without the error text.
func touchErrorClass(err error) string {
	switch {
	case errors.Is(err, model.ErrNotFound):
		return "not_found"
	case errors.Is(err, model.ErrUnavailable):
		return "unavailable"
	default:
		return "store"
	}
}

func (s *Service) touchAppPassword(ctx context.Context, orgID model.OrgID, id model.AppPasswordID, now time.Time) {
	if !s.auth.touchDue(id, now) {
		return
	}
	if err := s.d.Inbox.TouchAppPassword(ctx, orgID, id, now.UTC().Truncate(time.Microsecond)); err != nil && s.d.Logger != nil {
		s.d.Logger.WarnContext(ctx, "app password touch failed", "error_class", touchErrorClass(err))
	}
}
