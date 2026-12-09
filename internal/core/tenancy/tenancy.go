// Package tenancy creates organizations (tenants). Bootstrap backs the
// "concord-core bootstrap" command and the development seed
// (CONCORD_DEV_SEED_KEY, CONCORD_DEV_SEED_DOMAIN): it creates the
// organization, a live credential holding every scope (its secret is
// returned once) and, for the dev seed only, an already active domain with
// DKIM keys.
//
// Bootstrap is a platform operation: it is never reachable with a tenant's
// credentials.
package tenancy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/credential"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/authn"
)

// ActionBootstrap is the audit action of a bootstrap.
const ActionBootstrap = "organization.bootstrap"

// DefaultDailySendQuota is the daily recipient quota of a new organization.
const DefaultDailySendQuota = 1000

// MaxNameLen bounds an organization name in characters.
const MaxNameLen = 100

var slugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$`)

// CredentialIssuer issues platform credentials and authenticates keys
// (implemented by *credential.Service).
type CredentialIssuer interface {
	// Issue creates a credential through tx without principal checks.
	Issue(ctx context.Context, tx ports.Stores, orgID model.OrgID, in credential.IssueInput) (model.Credential, authn.Key, error)
	// Authenticate resolves a full key into its principal.
	Authenticate(ctx context.Context, secret string) (model.Principal, error)
}

// DomainProvisioner creates domains with DKIM keys (implemented by
// *domain.Service).
type DomainProvisioner interface {
	// CheckProvision normalizes name and reports, without writing anything,
	// every error Provision would return for it regardless of the store
	// state: an invalid or platform domain (ErrInvalid) or a missing key
	// manager (ErrUnavailable). Bootstrap calls it before creating the
	// organization so a misconfiguration leaves nothing behind.
	CheckProvision(name string) (string, error)
	// Provision creates a domain through tx in the given status.
	Provision(ctx context.Context, tx ports.Stores, orgID model.OrgID, name string, status model.DomainStatus) (model.Domain, error)
}

// Deps are the dependencies of Bootstrap.
type Deps struct {
	// Organizations stores the new organization.
	Organizations ports.OrganizationStore
	// Credentials finds an already seeded key.
	Credentials ports.CredentialStore
	// Domains finds an already seeded domain.
	Domains ports.DomainStore
	// Tx runs the credential, domain and audit writes atomically.
	Tx ports.Transactor
	// IDs generates the organization ID.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Issuer issues the admin key.
	Issuer CredentialIssuer
	// Provisioner creates the dev seed domain; required only with
	// BootstrapInput.ActiveDomain.
	Provisioner DomainProvisioner
	// Audit records the bootstrap.
	Audit *audit.Recorder
}

// BootstrapInput describes the organization to create.
type BootstrapInput struct {
	// Slug is the unique handle: 3-40 characters [a-z0-9-], not starting or
	// ending with "-".
	Slug string
	// Name is the display name (the slug when empty).
	Name string
	// Key, when set, is the admin key to store instead of a generated one
	// (CONCORD_DEV_SEED_KEY). It must be a live key. Bootstrapping again
	// with the same key returns the existing organization.
	Key *authn.Key
	// ActiveDomain, when set, is created already active with DKIM keys
	// (CONCORD_DEV_SEED_DOMAIN, development only).
	ActiveDomain string
	// DailySendQuota is the daily recipient quota (DefaultDailySendQuota
	// when zero).
	DailySendQuota int
}

// BootstrapResult is the outcome of Bootstrap.
type BootstrapResult struct {
	// Organization is the created (or existing) organization.
	Organization model.Organization
	// Credential is the admin credential.
	Credential model.Credential
	// Secret is the full admin key. Show it once.
	Secret string
	// Domain is the active seed domain, when requested.
	Domain *model.Domain
	// Existing reports that the preset key was already seeded and nothing
	// but a missing seed domain was created.
	Existing bool
}

// ValidateSlug checks an organization slug.
func ValidateSlug(slug string) error {
	if !slugRE.MatchString(slug) {
		return model.Invalid("slug", "must be 3-40 characters [a-z0-9-] without a leading or trailing hyphen")
	}
	return nil
}

// Bootstrap creates an organization with an admin credential holding every
// scope and, optionally, an active domain.
//
// Errors that do not depend on the store (validation, a platform or invalid
// seed domain, a missing KeyManager) are returned before the organization is
// created. The organization is stored before the seed transaction (the
// ports offer no compensating delete); with a preset key, a retry with the
// same key and slug adopts an organization a failed seed left behind.
func Bootstrap(ctx context.Context, deps Deps, in BootstrapInput) (BootstrapResult, error) {
	if deps.Organizations == nil || deps.Credentials == nil || deps.Domains == nil || deps.Tx == nil || deps.IDs == nil ||
		deps.Clock == nil || deps.Issuer == nil || deps.Audit == nil {
		return BootstrapResult{}, errors.New("tenancy: Organizations, Credentials, Domains, Tx, IDs, Clock, Issuer and Audit are required")
	}
	in, err := validate(deps, in)
	if err != nil {
		return BootstrapResult{}, err
	}
	if in.Key != nil {
		existing, found, err := reuse(ctx, deps, in)
		if err != nil || found {
			return existing, err
		}
	}
	org, err := createOrganization(ctx, deps, in)
	if err != nil {
		return BootstrapResult{}, err
	}
	res := BootstrapResult{Organization: org}
	err = deps.Tx.InTenantTx(ctx, org.ID, func(ctx context.Context, tx ports.Stores) error {
		return seed(ctx, deps, tx, in, &res)
	})
	if err != nil {
		return BootstrapResult{}, err //nolint:wrapcheck // errors are wrapped inside the transaction
	}
	return res, nil
}

// seed writes the admin credential, the optional domain and the audit event
// of a new organization through tx.
func seed(ctx context.Context, deps Deps, tx ports.Stores, in BootstrapInput, res *BootstrapResult) error {
	orgID := res.Organization.ID
	cred, key, err := deps.Issuer.Issue(ctx, tx, orgID, credential.IssueInput{
		Name: "bootstrap admin", Kind: model.CredentialLive, Scopes: model.AllScopes(), Key: in.Key,
	})
	if err != nil {
		return fmt.Errorf("tenancy: admin credential: %w", err)
	}
	res.Credential, res.Secret = cred, key.Reveal()
	if in.ActiveDomain != "" {
		dom, err := deps.Provisioner.Provision(ctx, tx, orgID, in.ActiveDomain, model.DomainActive)
		if err != nil {
			return fmt.Errorf("tenancy: seed domain: %w", err)
		}
		res.Domain = &dom
	}
	if _, err := deps.Audit.RecordSystem(ctx, tx.Audit, orgID, audit.Entry{Action: ActionBootstrap}); err != nil {
		return fmt.Errorf("tenancy: %w", err)
	}
	return nil
}

func validate(deps Deps, in BootstrapInput) (BootstrapInput, error) {
	if err := ValidateSlug(in.Slug); err != nil {
		return BootstrapInput{}, err
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		in.Name = in.Slug
	}
	if !utf8.ValidString(in.Name) || utf8.RuneCountInString(in.Name) > MaxNameLen || strings.ContainsFunc(in.Name, unicode.IsControl) {
		return BootstrapInput{}, model.Invalid("name", "must be 1-100 characters without control characters")
	}
	if in.Key != nil && in.Key.Kind() != authn.KindLive {
		return BootstrapInput{}, model.Invalid("key", "the seed key must be a concord_live_ key")
	}
	if in.DailySendQuota < 0 {
		return BootstrapInput{}, model.Invalid("daily_send_quota", "must not be negative")
	}
	if in.DailySendQuota == 0 {
		in.DailySendQuota = DefaultDailySendQuota
	}
	if in.ActiveDomain != "" {
		if deps.Provisioner == nil {
			return BootstrapInput{}, errors.New("tenancy: a DomainProvisioner is required for an active domain")
		}
		name, err := deps.Provisioner.CheckProvision(in.ActiveDomain)
		if err != nil {
			return BootstrapInput{}, fmt.Errorf("tenancy: active domain: %w", err)
		}
		in.ActiveDomain = name
	}
	return in, nil
}

// createOrganization stores the new organization. With a preset key the
// organization ID is derived from the key ID, so a seed whose credential
// write failed after the organization was stored (for example because the
// seed domain is owned by another organization) can be retried: the retry
// adopts the organization when it still has the same slug and no
// credentials at all.
func createOrganization(ctx context.Context, deps Deps, in BootstrapInput) (model.Organization, error) {
	var u model.UUID
	if in.Key != nil {
		u = seedOrgUUID(in.Key.KeyID())
	} else {
		var err error
		if u, err = deps.IDs.NewUUID(); err != nil {
			return model.Organization{}, fmt.Errorf("tenancy: new id: %w", err)
		}
	}
	org := model.Organization{
		ID:             model.NewOrgID(u),
		Slug:           in.Slug,
		Name:           in.Name,
		TrustTier:      model.TrustProbation,
		DailySendQuota: in.DailySendQuota,
		CreatedAt:      deps.Clock.Now(),
	}
	err := deps.Organizations.CreateOrganization(ctx, org)
	if err == nil {
		return org, nil
	}
	if in.Key != nil && errors.Is(err, model.ErrConflict) {
		if adopted, ok, aerr := adopt(ctx, deps, org.ID, in.Slug); aerr != nil {
			return model.Organization{}, aerr
		} else if ok {
			return adopted, nil
		}
	}
	return model.Organization{}, fmt.Errorf("tenancy: create organization: %w", err)
}

// adopt returns the organization a failed seed with the same preset key left
// behind: same derived ID, same slug and no credential, revoked or not.
func adopt(ctx context.Context, deps Deps, id model.OrgID, slug string) (model.Organization, bool, error) {
	org, err := deps.Organizations.GetOrganization(ctx, id)
	if errors.Is(err, model.ErrNotFound) {
		return model.Organization{}, false, nil
	}
	if err != nil {
		return model.Organization{}, false, fmt.Errorf("tenancy: find seed organization: %w", err)
	}
	if org.Slug != slug {
		return model.Organization{}, false, nil
	}
	creds, err := deps.Credentials.ListCredentials(ctx, id, true, model.PageRequest{Size: 1})
	if err != nil {
		return model.Organization{}, false, fmt.Errorf("tenancy: seed organization credentials: %w", err)
	}
	return org, len(creds.Items) == 0, nil
}

// seedOrgUUID derives a stable version 8 UUID from a preset key ID.
func seedOrgUUID(keyID string) model.UUID {
	sum := sha256.Sum256([]byte("concord.tenancy.seed-org:" + keyID))
	var u model.UUID
	copy(u[:], sum[:16])
	u[6] = (u[6] & 0x0f) | 0x80 // version 8 (RFC 9562 custom)
	u[8] = (u[8] & 0x3f) | 0x80 // RFC 9562 variant
	return u
}

// reuse returns the existing seed when the preset key is already stored. The
// key must authenticate and belong to an organization with the same slug.
func reuse(ctx context.Context, deps Deps, in BootstrapInput) (BootstrapResult, bool, error) {
	if _, err := deps.Credentials.GetCredentialByKeyID(ctx, in.Key.KeyID()); errors.Is(err, model.ErrNotFound) {
		return BootstrapResult{}, false, nil
	} else if err != nil {
		return BootstrapResult{}, false, fmt.Errorf("tenancy: find seed key: %w", err)
	}
	principal, err := deps.Issuer.Authenticate(ctx, in.Key.Reveal())
	if err != nil {
		return BootstrapResult{}, false, fmt.Errorf("tenancy: the seed key id is taken by another or revoked key: %w", model.ErrConflict)
	}
	org, err := deps.Organizations.GetOrganization(ctx, principal.OrgID)
	if err != nil {
		return BootstrapResult{}, false, fmt.Errorf("tenancy: seed organization: %w", err)
	}
	if org.Slug != in.Slug {
		return BootstrapResult{}, false, fmt.Errorf("tenancy: the seed key belongs to organization %q: %w", org.Slug, model.ErrConflict)
	}
	cred, err := deps.Credentials.GetCredential(ctx, org.ID, principal.CredentialID)
	if err != nil {
		return BootstrapResult{}, false, fmt.Errorf("tenancy: seed credential: %w", err)
	}
	res := BootstrapResult{Organization: org, Credential: cred, Secret: in.Key.Reveal(), Existing: true}
	if in.ActiveDomain == "" {
		return res, true, nil
	}
	dom, err := deps.Domains.GetDomainByName(ctx, org.ID, in.ActiveDomain)
	if err == nil {
		res.Domain = &dom
		return res, true, nil
	}
	if !errors.Is(err, model.ErrNotFound) {
		return BootstrapResult{}, false, fmt.Errorf("tenancy: seed domain: %w", err)
	}
	err = deps.Tx.InTenantTx(ctx, org.ID, func(ctx context.Context, tx ports.Stores) error {
		dom, err := deps.Provisioner.Provision(ctx, tx, org.ID, in.ActiveDomain, model.DomainActive)
		if err != nil {
			return fmt.Errorf("tenancy: seed domain: %w", err)
		}
		res.Domain = &dom
		return nil
	})
	if err != nil {
		return BootstrapResult{}, false, err //nolint:wrapcheck // errors are wrapped inside the transaction
	}
	return res, true, nil
}
