// Package dnsprovider is the DNS provider automation use case (ADR-016,
// docs/DNS.md): a customer connects the DNS provider that hosts a domain's
// zone, and Concord publishes the domain's DNS plan there (ApplyDNSPlan),
// with a dry run first.
//
// Security properties:
//
//   - Credentials are write-only. They are checked with one read call to
//     the provider, sealed by the ports.KeyManager with
//     model.DNSCredentialsAAD and never returned, logged or put in errors.
//   - Provider failures surface only as a stable code
//     (model.DNSProviderErrorCode); provider response text is never stored,
//     logged or returned, since it may echo request data.
//   - Apply never deletes a record the plan does not own (domain.Service.Diff)
//     and refuses to merge an SPF record it cannot keep valid. Writes are
//     read back and undone per record set when a provider stops partway or
//     reports a change it did not make, and an SPF record is never added
//     next to another one.
//   - Provider calls run with a deadline (Deps.Timeout) against the fixed
//     endpoints of the provider drivers; no tenant input selects a host.
package dnsprovider

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"

	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/domain"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// Idempotency operations and audit actions.
const (
	OperationConnect = "dns_provider.connect"
	ActionConnect    = "dns_provider.connect"
	ActionDelete     = "dns_provider.delete"
	ActionApply      = "dns_provider.apply"
)

// DefaultTimeout bounds one use case's provider calls.
const DefaultTimeout = 20 * time.Second

// MetadataErrorCode is the error metadata key carrying the
// model.DNSProviderErrorCode of a provider failure.
const MetadataErrorCode = "dns_provider_error"

// Domains is the part of domain.Service this use case needs.
type Domains interface {
	// Plan returns a domain and its DNS plan (no scope check).
	Plan(ctx context.Context, orgID model.OrgID, id model.DomainID) (model.Domain, []model.DNSRecord, error)
	// ApplyPlan returns a domain, its DNS plan and the records of erased
	// DKIM keys an apply removes (no scope check).
	ApplyPlan(ctx context.Context, orgID model.OrgID, id model.DomainID) (d model.Domain, plan, withdraw []model.DNSRecord, err error)
	// Diff compares a plan and the withdrawn records with a zone.
	Diff(ctx context.Context, plan, withdraw []model.DNSRecord, zone []model.ZoneRecord) domain.ZoneDiff
	// Verify checks the published records now (dns:write).
	Verify(ctx context.Context, p model.Principal, rawID, idempotencyKey string) (model.Domain, []model.DNSCheck, error)
}

// Deps are the dependencies of Service; all but Logger and Timeout are
// required.
type Deps struct {
	// Connections reads connections outside transactions.
	Connections ports.DNSConnectionStore
	// Domains plans, diffs and verifies.
	Domains Domains
	// Providers opens provider clients.
	Providers ports.DNSProviders
	// Tx runs writes atomically with their audit events.
	Tx ports.Transactor
	// Idempotency reserves idempotency keys of Connect.
	Idempotency ports.IdempotencyStore
	// Keys seals and opens credentials.
	Keys ports.KeyManager
	// IDs generates connection IDs.
	IDs ports.IDGenerator
	// Clock is the time source.
	Clock ports.Clock
	// Audit records connect, delete and apply.
	Audit *audit.Recorder
	// Logger receives provider failure codes (default: discard).
	Logger *slog.Logger
	// Timeout bounds the provider calls of one request (default
	// DefaultTimeout).
	Timeout time.Duration
}

// Service implements DNSProviderService. It is safe for concurrent use.
type Service struct {
	d    Deps
	once audit.Idempotent
}

// New validates deps and returns the service.
func New(deps Deps) (*Service, error) {
	if deps.Connections == nil || deps.Domains == nil || deps.Providers == nil || deps.Tx == nil || deps.Idempotency == nil ||
		deps.Keys == nil || deps.IDs == nil || deps.Clock == nil || deps.Audit == nil {
		return nil, errors.New("dnsprovider: every dependency except Logger and Timeout is required")
	}
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.DiscardHandler)
	}
	if deps.Timeout <= 0 {
		deps.Timeout = DefaultTimeout
	}
	return &Service{d: deps, once: audit.Idempotent{Store: deps.Idempotency, Tx: deps.Tx, Clock: deps.Clock}}, nil
}

func requireScope(p model.Principal, scope model.Scope) error {
	if p.OrgID == "" {
		return model.ErrUnauthenticated
	}
	if !p.HasScope(scope) {
		return model.ErrPermissionDenied
	}
	return nil
}

// domainID parses rawID and applies the domain binding of p.
func domainID(p model.Principal, rawID string) (model.DomainID, error) {
	id, err := model.ParseDomainID(strings.TrimSpace(rawID))
	if err != nil {
		return "", fmt.Errorf("dnsprovider: %w", err)
	}
	if p.DomainID != "" && id != p.DomainID {
		return "", fmt.Errorf("dnsprovider: %w", model.ErrNotFound)
	}
	return id, nil
}

func validateKey(key string) error {
	if key == "" {
		return nil
	}
	if err := model.ValidateIdempotencyKey(key); err != nil {
		return fmt.Errorf("dnsprovider: %w", err)
	}
	return nil
}

// Providers lists the enabled providers and their credential fields
// (dns:read).
func (s *Service) Providers(p model.Principal) ([]ports.DNSProviderInfo, error) {
	if err := requireScope(p, model.ScopeDNSRead); err != nil {
		return nil, err
	}
	return s.d.Providers.Providers(), nil
}

// ConnectInput describes a provider connection to create.
type ConnectInput struct {
	// DomainID is the domain whose records the connection publishes.
	DomainID string
	// Provider is the provider name ("cloudflare").
	Provider string
	// Zone is the provider zone holding the domain; empty means the
	// domain's registrable name (eTLD+1).
	Zone string
	// Credentials are the provider credential fields. Write-only.
	Credentials map[string]string
	// IdempotencyKey makes retries return the same connection.
	IdempotencyKey string
}

// Connect stores a provider connection for a domain (dns:write) after one
// read call proves the credentials can see the zone. A domain has at most
// one connection (ErrConflict); delete it to replace it.
func (s *Service) Connect(ctx context.Context, principal model.Principal, in ConnectInput) (model.DNSConnection, error) {
	if err := requireScope(principal, model.ScopeDNSWrite); err != nil {
		return model.DNSConnection{}, err
	}
	id, err := domainID(principal, in.DomainID)
	if err != nil {
		return model.DNSConnection{}, err
	}
	if err := validateKey(in.IdempotencyKey); err != nil {
		return model.DNSConnection{}, err
	}
	provider := strings.TrimSpace(in.Provider)
	if !model.ValidDNSProviderName(provider) {
		return model.DNSConnection{}, model.Invalid("provider", "must be one of the providers ListDNSProviders returns")
	}
	targetDomain, _, err := s.d.Domains.Plan(ctx, principal.OrgID, id)
	if err != nil {
		return model.DNSConnection{}, err //nolint:wrapcheck // domain errors are already wrapped
	}
	zone, err := zoneFor(targetDomain.Name, in.Zone)
	if err != nil {
		return model.DNSConnection{}, err
	}
	client, err := s.d.Providers.Open(provider, in.Credentials)
	if err != nil {
		return model.DNSConnection{}, fmt.Errorf("dnsprovider: %w", err)
	}
	callCtx, cancel := context.WithTimeout(ctx, s.d.Timeout)
	_, err = client.GetRecords(callCtx, zone)
	cancel()
	if err != nil {
		return model.DNSConnection{}, s.providerFailure(ctx, principal.OrgID, id, "connect", err)
	}
	var created model.DNSConnection
	out, err := s.once.Run(ctx, principal.OrgID, OperationConnect, in.IdempotencyKey,
		audit.RequestHash(principal.ActorID(), string(id), provider, zone, credentialsDigest(in.Credentials)),
		func(ctx context.Context, tx ports.Stores) (string, []byte, error) {
			var err error
			if created, err = s.create(ctx, tx, principal, targetDomain.ID, provider, zone, in.Credentials); err != nil {
				return "", nil, err
			}
			return string(created.ID), nil, nil
		})
	if err != nil {
		return model.DNSConnection{}, err //nolint:wrapcheck // use-case errors are returned unchanged
	}
	if !out.Replayed {
		return created, nil
	}
	c, err := s.d.Connections.GetDNSConnection(ctx, principal.OrgID, id)
	if err != nil {
		return model.DNSConnection{}, fmt.Errorf("dnsprovider: get: %w", err)
	}
	if string(c.ID) != out.ResourceID {
		// The connection created by the first request was replaced since.
		return model.DNSConnection{}, fmt.Errorf("dnsprovider: %w", model.ErrNotFound)
	}
	return c, nil
}

// credentialsDigest fingerprints credentials for the idempotency hash
// without storing them.
func credentialsDigest(creds map[string]string) string {
	keys := slices.Sorted(maps.Keys(creds))
	fields := make([]string, 0, 2*len(keys))
	for _, k := range keys {
		fields = append(fields, k, creds[k])
	}
	sum := audit.RequestHash(fields...)
	return hex.EncodeToString(sum[:])
}

// zoneFor normalizes the zone of a connection for domain name: by default
// the registrable domain, otherwise the given zone, which must be the
// domain itself or one of its parents (and not a public suffix).
func zoneFor(name, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		if z, err := publicsuffix.EffectiveTLDPlusOne(name); err == nil {
			return z, nil
		}
		return name, nil
	}
	zone, err := domain.NormalizeName(raw)
	if err != nil {
		return "", model.Invalid("zone", "must be a domain name that is not a public suffix")
	}
	if zone != name && !strings.HasSuffix(name, "."+zone) {
		return "", model.Invalid("zone", "must be the domain or one of its parent domains")
	}
	return zone, nil
}

func (s *Service) create(ctx context.Context, tx ports.Stores, principal model.Principal, id model.DomainID, provider, zone string,
	creds map[string]string,
) (model.DNSConnection, error) {
	u, err := s.d.IDs.NewUUID()
	if err != nil {
		return model.DNSConnection{}, fmt.Errorf("dnsprovider: new id: %w", err)
	}
	now := s.d.Clock.Now()
	connection := model.DNSConnection{
		ID: model.NewDNSConnectionID(u), OrgID: principal.OrgID, DomainID: id, Provider: provider, Zone: zone,
		Status: model.DNSConnectionActive, CreatedAt: now, UpdatedAt: now,
	}
	plain, err := json.Marshal(creds)
	if err != nil {
		return model.DNSConnection{}, errors.New("dnsprovider: encoding the credentials failed")
	}
	if connection.CredentialsSealed, err = s.d.Keys.Encrypt(ctx, plain, model.DNSCredentialsAAD(principal.OrgID, connection.ID, provider)); err != nil {
		return model.DNSConnection{}, fmt.Errorf("dnsprovider: sealing the credentials: %w", err)
	}
	clear(plain)
	if err := tx.DNSConnections.CreateDNSConnection(ctx, principal.OrgID, connection); err != nil {
		return model.DNSConnection{}, fmt.Errorf("dnsprovider: create: %w", err)
	}
	if _, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionConnect}); err != nil {
		return model.DNSConnection{}, err //nolint:wrapcheck // audit errors are already wrapped
	}
	return connection, nil
}

// Get returns the connection of a domain (dns:read). Errors: ErrNotFound
// when the domain has none.
func (s *Service) Get(ctx context.Context, p model.Principal, rawDomainID string) (model.DNSConnection, error) {
	if err := requireScope(p, model.ScopeDNSRead); err != nil {
		return model.DNSConnection{}, err
	}
	id, err := domainID(p, rawDomainID)
	if err != nil {
		return model.DNSConnection{}, err
	}
	c, err := s.d.Connections.GetDNSConnection(ctx, p.OrgID, id)
	if err != nil {
		return model.DNSConnection{}, fmt.Errorf("dnsprovider: get: %w", err)
	}
	return c, nil
}

// List returns the organization's connections, newest first (dns:read). A
// domain-bound principal only sees its own domain's connection.
func (s *Service) List(ctx context.Context, principal model.Principal, page model.PageRequest) (model.Page[model.DNSConnection], error) {
	if err := requireScope(principal, model.ScopeDNSRead); err != nil {
		return model.Page[model.DNSConnection]{}, err
	}
	if principal.DomainID != "" {
		if page.Cursor != "" {
			return model.Page[model.DNSConnection]{}, model.Invalid("page_token", "malformed cursor")
		}
		c, err := s.d.Connections.GetDNSConnection(ctx, principal.OrgID, principal.DomainID)
		if errors.Is(err, model.ErrNotFound) {
			return model.Page[model.DNSConnection]{}, nil
		}
		if err != nil {
			return model.Page[model.DNSConnection]{}, fmt.Errorf("dnsprovider: list: %w", err)
		}
		return model.Page[model.DNSConnection]{Items: []model.DNSConnection{c}}, nil
	}
	out, err := s.d.Connections.ListDNSConnections(ctx, principal.OrgID, page)
	if err != nil {
		return model.Page[model.DNSConnection]{}, fmt.Errorf("dnsprovider: list: %w", err)
	}
	return out, nil
}

// Delete removes the connection of a domain and its sealed credentials
// (dns:write). Records already published stay in the zone. Deleting is
// naturally idempotent; a non-empty idempotency key is only validated.
func (s *Service) Delete(ctx context.Context, principal model.Principal, rawDomainID, idempotencyKey string) error {
	if err := requireScope(principal, model.ScopeDNSWrite); err != nil {
		return err
	}
	id, err := domainID(principal, rawDomainID)
	if err != nil {
		return err
	}
	if err := validateKey(idempotencyKey); err != nil {
		return err
	}
	return s.d.Tx.InTenantTx(ctx, principal.OrgID, func(ctx context.Context, tx ports.Stores) error { //nolint:wrapcheck // errors are wrapped inside
		if err := tx.DNSConnections.DeleteDNSConnection(ctx, principal.OrgID, id); err != nil {
			return fmt.Errorf("dnsprovider: delete: %w", err)
		}
		_, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionDelete})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
}

// ApplyInput describes an apply.
type ApplyInput struct {
	// DomainID is the domain whose plan is applied.
	DomainID string
	// DryRun computes the changes without writing to the zone.
	DryRun bool
	// IdempotencyKey is validated only: applying is naturally idempotent
	// (a second apply finds every record in place).
	IdempotencyKey string
}

// Apply publishes the domain's DNS plan through its provider connection
// (dns:write): it reads the zone, computes the changes (domain.Service.Diff)
// and, unless DryRun, writes them one record set at a time (write), then
// verifies the domain. Every write is read back; a set that did not change
// as asked is undone and the apply fails with change_incomplete (or
// partially_applied when the undo fails too), never claiming success.
// Conflicts are reported, never forced. The connection's status records
// the outcome.
func (s *Service) Apply(ctx context.Context, principal model.Principal, in ApplyInput) (model.DNSApplyResult, error) {
	if err := requireScope(principal, model.ScopeDNSWrite); err != nil {
		return model.DNSApplyResult{}, err
	}
	id, err := domainID(principal, in.DomainID)
	if err != nil {
		return model.DNSApplyResult{}, err
	}
	if err := validateKey(in.IdempotencyKey); err != nil {
		return model.DNSApplyResult{}, err
	}
	res, err := s.applyForOrg(ctx, principal.OrgID, id, in.DryRun, func(ctx context.Context, tx ports.Stores) error {
		_, err := s.d.Audit.Record(ctx, tx.Audit, principal, audit.Entry{Action: ActionApply})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	if errors.Is(err, errApplyBusy) {
		rej := model.Reject(reason.Unavailable, "Another apply of this domain's DNS plan is running. Retry when it has finished.")
		rej.Metadata = map[string]string{"retry_after": "5"}
		return model.DNSApplyResult{}, rej //nolint:wrapcheck // a rejection is returned as is
	}
	if err != nil || in.DryRun {
		return res, err
	}
	if dom, checks, err := s.d.Domains.Verify(ctx, principal, string(id), ""); err == nil {
		res.Domain, res.Checks = dom, checks
	} else {
		// The records are written; verification runs again in the drift
		// loop. Only the class of the error is logged.
		s.d.Logger.WarnContext(ctx, "dns apply: verification after apply failed",
			"org_id", string(principal.OrgID), "domain_id", string(id), "unavailable", errors.Is(err, model.ErrUnavailable))
	}
	return res, nil
}

// PublishDNS applies a domain's DNS plan through its provider connection
// as the platform (the DKIM rotator publishes a new key set and removes
// erased keys this way): it writes like Apply, audits the apply with the
// system as the actor, and does not verify the domain afterwards (the
// caller checks what it needs). Errors: ErrNotFound when the domain has no
// provider connection; ErrConflict while another apply of the domain runs;
// otherwise the provider failures of Apply (secret-free).
func (s *Service) PublishDNS(ctx context.Context, orgID model.OrgID, id model.DomainID) error {
	_, err := s.applyForOrg(ctx, orgID, id, false, func(ctx context.Context, tx ports.Stores) error {
		_, err := s.d.Audit.RecordSystem(ctx, tx.Audit, orgID, audit.Entry{Action: ActionApply})
		return err //nolint:wrapcheck // audit errors are already wrapped
	})
	return err
}

// errApplyBusy reports that another apply of the domain holds its lease.
var errApplyBusy = fmt.Errorf("dnsprovider: another apply of the domain is running: %w", model.ErrConflict)

// applyForOrg is Apply without the principal: it plans, diffs and, unless
// dryRun, writes the changes and records the outcome on the connection,
// auditing a write through audited in the same transaction.
func (s *Service) applyForOrg(ctx context.Context, orgID model.OrgID, id model.DomainID, dryRun bool,
	audited func(context.Context, ports.Stores) error,
) (model.DNSApplyResult, error) {
	conn, err := s.d.Connections.GetDNSConnection(ctx, orgID, id)
	if err != nil {
		return model.DNSApplyResult{}, fmt.Errorf("dnsprovider: get: %w", err)
	}
	targetDomain, plan, withdraw, err := s.d.Domains.ApplyPlan(ctx, orgID, id)
	if err != nil {
		return model.DNSApplyResult{}, err //nolint:wrapcheck // domain errors are already wrapped
	}
	client, err := s.open(ctx, conn)
	if err != nil {
		return model.DNSApplyResult{}, err
	}
	if !dryRun {
		release, err := s.lease(ctx, orgID, id)
		if err != nil {
			return model.DNSApplyResult{}, err
		}
		defer release()
	}
	callCtx, cancel := context.WithTimeout(ctx, s.d.Timeout)
	defer cancel()
	zone, err := client.GetRecords(callCtx, conn.Zone)
	if err != nil {
		return model.DNSApplyResult{}, s.recordFailure(ctx, conn, "read", err)
	}
	diff := s.d.Domains.Diff(ctx, plan, withdraw, zone)
	res := model.DNSApplyResult{Domain: targetDomain, Connection: conn, DryRun: dryRun, Changes: diff.Changes}
	if dryRun {
		if conn.Status != model.DNSConnectionActive {
			res.Connection, err = s.setState(ctx, conn, model.DNSConnectionState{Status: model.DNSConnectionActive, At: s.d.Clock.Now()}, nil)
		}
		return res, err
	}
	if err := s.write(callCtx, client, conn.Zone, diff); err != nil {
		return model.DNSApplyResult{}, s.recordFailure(ctx, conn, "write", err)
	}
	now := s.d.Clock.Now()
	res.Connection, err = s.setState(ctx, conn, model.DNSConnectionState{Status: model.DNSConnectionActive, AppliedAt: now, At: now}, audited)
	if err != nil {
		return model.DNSApplyResult{}, err
	}
	return res, nil
}

// leaseTTL is how long an apply holds its domain's lease: the write phase
// runs on one Timeout, an undo on another, and the rest is margin.
func (s *Service) leaseTTL() time.Duration { return 3 * s.d.Timeout }

// lease takes the apply lease of a domain, so that applies of the same
// domain never interleave their reads and writes, also across replicas. It
// returns the function that releases it.
func (s *Service) lease(ctx context.Context, orgID model.OrgID, id model.DomainID) (func(), error) {
	u, err := s.d.IDs.NewUUID()
	if err != nil {
		return nil, fmt.Errorf("dnsprovider: new lease holder: %w", err)
	}
	holder := u.String()
	err = s.d.Connections.AcquireDNSApplyLease(ctx, orgID, id, holder, s.d.Clock.Now(), s.leaseTTL())
	if errors.Is(err, model.ErrConflict) {
		return nil, errApplyBusy
	}
	if err != nil {
		return nil, fmt.Errorf("dnsprovider: lease: %w", err)
	}
	return func() {
		if err := s.d.Connections.ReleaseDNSApplyLease(context.WithoutCancel(ctx), orgID, id, holder); err != nil {
			// The lease expires by itself.
			s.d.Logger.WarnContext(ctx, "dns apply: releasing the lease failed", "org_id", string(orgID), "domain_id", string(id))
		}
	}, nil
}

// open decrypts a connection's credentials and opens its client.
func (s *Service) open(ctx context.Context, conn model.DNSConnection) (ports.DNSZoneClient, error) {
	plain, err := s.d.Keys.Decrypt(ctx, conn.CredentialsSealed, model.DNSCredentialsAAD(conn.OrgID, conn.ID, conn.Provider))
	if err != nil {
		return nil, fmt.Errorf("dnsprovider: opening the credentials: %w", err)
	}
	var creds map[string]string
	err = json.Unmarshal(plain, &creds)
	clear(plain)
	if err != nil {
		return nil, errors.New("dnsprovider: the stored credentials are corrupt")
	}
	client, err := s.d.Providers.Open(conn.Provider, creds)
	if err != nil {
		if errors.Is(err, model.ErrInvalid) {
			return nil, model.Reject(reason.InvalidArgument, //nolint:wrapcheck // a rejection is returned as is
				"The DNS provider of this connection is not enabled or its credentials are no longer accepted. Delete the connection and connect again.")
		}
		return nil, fmt.Errorf("dnsprovider: open: %w", err)
	}
	return client, nil
}

// write applies diff one record set (name and type) at a time, so a
// failure touches a single set and earlier sets stay correctly applied.
// Within a set it deletes first, then appends, and reads the zone back
// after each step: drivers write one record per provider call and are not
// atomic, and a provider may report a change it did not make. A set whose
// read-back does not show the change is undone (undo). An SPF record is
// never appended next to another one at the same name.
func (s *Service) write(ctx context.Context, client ports.DNSZoneClient, zone string, diff domain.ZoneDiff) error {
	for _, set := range recordSets(diff) {
		if err := s.writeSet(ctx, client, zone, set); err != nil {
			return err
		}
	}
	return nil
}

// recordSet is the part of an apply that changes one name and type.
type recordSet struct {
	name string
	typ  model.DNSRecordType
	del  []model.ZoneRecord
	add  []model.ZoneRecord
}

func recordKey(r model.ZoneRecord) string {
	return strings.ToLower(strings.TrimSuffix(r.Name, ".")) + " " + string(r.Type)
}

// recordSets groups diff by name and type, in the order the sets first
// appear (deletes before appends).
func recordSets(diff domain.ZoneDiff) []*recordSet {
	var out []*recordSet
	byKey := map[string]*recordSet{}
	get := func(r model.ZoneRecord) *recordSet {
		k := recordKey(r)
		if set, ok := byKey[k]; ok {
			return set
		}
		set := &recordSet{name: strings.ToLower(strings.TrimSuffix(r.Name, ".")), typ: r.Type}
		byKey[k] = set
		out = append(out, set)
		return set
	}
	for _, r := range diff.Delete {
		set := get(r)
		set.del = append(set.del, r)
	}
	for _, r := range diff.Append {
		set := get(r)
		set.add = append(set.add, r)
	}
	return out
}

// present returns the records of want that zone holds.
func present(zone, want []model.ZoneRecord) []model.ZoneRecord {
	var out []model.ZoneRecord
	for _, w := range want {
		if slices.ContainsFunc(zone, w.Same) {
			out = append(out, w)
		}
	}
	return out
}

// missing returns the records of want that zone does not hold.
func missing(zone, want []model.ZoneRecord) []model.ZoneRecord {
	var out []model.ZoneRecord
	for _, w := range want {
		if !slices.ContainsFunc(zone, w.Same) {
			out = append(out, w)
		}
	}
	return out
}

// spfCount counts the SPF records of zone at the set's name.
func (set *recordSet) spfCount(zone []model.ZoneRecord) int {
	n := 0
	for _, r := range zone {
		if r.Type == model.DNSTypeTXT && strings.EqualFold(strings.TrimSuffix(r.Name, "."), set.name) && domain.IsSPF(r.Value) {
			n++
		}
	}
	return n
}

func hasSPF(recs []model.ZoneRecord) bool {
	return slices.ContainsFunc(recs, func(r model.ZoneRecord) bool { return r.Type == model.DNSTypeTXT && domain.IsSPF(r.Value) })
}

// writeSet deletes and appends one record set, checking each step by
// reading the zone back, and undoes the set when a step did not happen as
// asked.
func (s *Service) writeSet(ctx context.Context, client ports.DNSZoneClient, zone string, set *recordSet) error {
	var have []model.ZoneRecord
	if len(set.del) > 0 {
		derr := client.DeleteRecords(ctx, zone, set.del)
		var gerr error
		have, gerr = client.GetRecords(ctx, zone)
		if err := cmp.Or(derr, gerr); err != nil || len(present(have, set.del)) > 0 {
			return s.undo(ctx, client, zone, set, err)
		}
	}
	if len(set.add) == 0 {
		return nil
	}
	spf := hasSPF(set.add)
	if spf && have == nil {
		var gerr error
		if have, gerr = client.GetRecords(ctx, zone); gerr != nil {
			return s.undo(ctx, client, zone, set, gerr)
		}
	}
	if spf && set.spfCount(have) > 0 {
		// Another SPF record appeared since the zone was read (or a delete
		// did not happen): a second one would break SPF for the domain.
		return s.undo(ctx, client, zone, set, nil)
	}
	aerr := client.AppendRecords(ctx, zone, set.add)
	have, gerr := client.GetRecords(ctx, zone)
	if err := cmp.Or(aerr, gerr); err != nil || len(missing(have, set.add)) > 0 || (spf && set.spfCount(have) > 1) {
		return s.undo(ctx, client, zone, set, err)
	}
	return nil
}

// undo puts a record set back as it was before writeSet: it deletes the
// records writeSet added that are present and re-adds the deleted ones
// that are missing, never next to another SPF record. It runs on its own
// deadline, so it also completes after the caller's context ends, and
// trusts only what it reads back. It returns the error to report: cause
// (change_incomplete when cause is nil) when the set is back as it was,
// partially_applied, naming the set, when it is not.
func (s *Service) undo(ctx context.Context, client ports.DNSZoneClient, zone string, set *recordSet, cause error) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.d.Timeout)
	defer cancel()
	// Write errors only explain a failed undo: success is judged by the
	// reads.
	var werr error
	have, err := client.GetRecords(rctx, zone)
	if added := present(have, set.add); err == nil && len(added) > 0 {
		werr = client.DeleteRecords(rctx, zone, added)
		have, err = client.GetRecords(rctx, zone)
	}
	if lost := missing(have, set.del); err == nil && len(lost) > 0 && (!hasSPF(lost) || set.spfCount(have) == 0) {
		werr = cmp.Or(werr, client.AppendRecords(rctx, zone, lost))
		have, err = client.GetRecords(rctx, zone)
	}
	if err != nil || len(present(have, set.add)) > 0 || len(missing(have, set.del)) > 0 {
		s.d.Logger.ErrorContext(ctx, "dns apply: undoing a partial change failed",
			"zone", zone, "name", set.name, "type", string(set.typ), "code", string(errorCode(cmp.Or(err, werr))))
		return &model.DNSProviderError{Code: model.DNSErrPartial, Name: set.name, Type: set.typ}
	}
	s.d.Logger.WarnContext(ctx, "dns apply: a partial change was undone",
		"zone", zone, "name", set.name, "type", string(set.typ), "code", string(errorCode(cause)))
	if cause != nil {
		return cause
	}
	return &model.DNSProviderError{Code: model.DNSErrIncomplete}
}

// setState records a connection state, with the audit event audited
// writes when it is set.
func (s *Service) setState(ctx context.Context, conn model.DNSConnection, st model.DNSConnectionState,
	audited func(context.Context, ports.Stores) error,
) (model.DNSConnection, error) {
	var out model.DNSConnection
	err := s.d.Tx.InTenantTx(ctx, conn.OrgID, func(ctx context.Context, tx ports.Stores) error {
		var err error
		if out, err = tx.DNSConnections.UpdateDNSConnectionState(ctx, conn.OrgID, conn.ID, st); err != nil {
			return fmt.Errorf("dnsprovider: update state: %w", err)
		}
		if audited != nil {
			return audited(ctx, tx)
		}
		return nil
	})
	if err != nil {
		return model.DNSConnection{}, err //nolint:wrapcheck // errors are wrapped inside the transaction
	}
	return out, nil
}

// recordFailure stores a provider failure on the connection and returns the
// caller-facing error.
func (s *Service) recordFailure(ctx context.Context, conn model.DNSConnection, op string, err error) error {
	out := s.providerFailure(ctx, conn.OrgID, conn.DomainID, op, err)
	code := errorCode(err)
	if code == "" || ctx.Err() != nil {
		return out
	}
	st := model.DNSConnectionState{Status: model.DNSConnectionFailing, LastErrorCode: code, At: s.d.Clock.Now()}
	if _, serr := s.setState(context.WithoutCancel(ctx), conn, st, nil); serr != nil {
		s.d.Logger.WarnContext(ctx, "dns apply: recording the connection state failed",
			"org_id", string(conn.OrgID), "domain_id", string(conn.DomainID))
	}
	return out
}

// errorCode returns the provider error code of err (empty when err is not a
// provider failure).
func errorCode(err error) model.DNSProviderErrorCode {
	var pe *model.DNSProviderError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// providerFailure logs a provider failure by code and maps it to a
// secret-free caller error.
func (s *Service) providerFailure(ctx context.Context, orgID model.OrgID, id model.DomainID, op string, err error) error {
	code := errorCode(err)
	s.d.Logger.WarnContext(ctx, "dns provider call failed",
		"org_id", string(orgID), "domain_id", string(id), "op", op, "code", string(code))
	if code == "" {
		if ctx.Err() != nil {
			return ctx.Err() //nolint:wrapcheck // the caller's own cancellation
		}
		if errors.Is(err, model.ErrInvalid) {
			return fmt.Errorf("dnsprovider: %w", err)
		}
		return fmt.Errorf("dnsprovider: provider call failed: %w", model.ErrUnavailable)
	}
	rej := providerRejection(code)
	var pe *model.DNSProviderError
	if errors.As(err, &pe) && pe.Name != "" {
		rej.Message += fmt.Sprintf(" Records: %s %s.", pe.Name, pe.Type)
	}
	rej.Metadata = map[string]string{MetadataErrorCode: string(code)}
	if code == model.DNSErrRateLimited {
		rej.Metadata["retry_after"] = "60"
	}
	return rej
}

var providerMessages = map[model.DNSProviderErrorCode]struct {
	reason reason.Reason
	msg    string
}{
	model.DNSErrAuth: {
		reason.InvalidArgument,
		"The DNS provider rejected the credentials. Check the token and that it may read and edit DNS records of the zone.",
	},
	model.DNSErrZoneNotFound: {
		reason.InvalidArgument,
		"The DNS provider has no such zone, or the credentials cannot see it. Check the zone name and the token's zone access.",
	},
	model.DNSErrRejected: {
		reason.InvalidArgument,
		"The DNS provider refused the change. Check the zone for records that conflict with the DNS plan, or publish the plan by hand.",
	},
	model.DNSErrIncomplete: {
		reason.Unavailable,
		"The DNS provider did not make the whole change, or the zone changed during the apply. The affected records were put back as they were. Apply again.",
	},
	model.DNSErrPartial: {
		reason.InvalidArgument,
		"The DNS provider made only part of a change and it could not be undone. Check the records named in this error in your zone, then apply again.",
	},
	model.DNSErrRateLimited: {reason.RateLimited, "The DNS provider is throttling requests. Retry later."},
	model.DNSErrTimeout:     {reason.Unavailable, "The DNS provider did not answer in time. Retry later."},
	model.DNSErrUnavailable: {reason.Unavailable, "The DNS provider is unavailable. Retry later."},
}

func providerRejection(code model.DNSProviderErrorCode) *model.RejectionError {
	m, ok := providerMessages[code]
	if !ok {
		m = providerMessages[model.DNSErrUnavailable]
	}
	return model.Reject(m.reason, m.msg)
}
