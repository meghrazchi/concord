// Package memory is the in-memory driver of every Mail Core store port and of
// the Transactor. It is used by unit tests and local development
// (CONCORD_STORE_DRIVER=memory) and passes the same contract suites
// (ports/porttest) as the PostgreSQL driver. It is safe for concurrent use;
// data is lost when the process exits.
//
// Transactions are serialized: InTenantTx holds the store's write lock for
// the whole transaction and restores a snapshot of every table on rollback.
package memory

import (
	"cmp"
	"context"
	"encoding/base64"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Name is the driver name used in CONCORD_STORE_DRIVER.
const Name = "memory"

// state holds every table. It is only accessed through a view.
type state struct {
	orgs  map[model.OrgID]model.Organization
	slugs map[string]model.OrgID

	creds  map[model.CredentialID]model.Credential
	keyIDs map[string]model.CredentialID

	domains     map[model.DomainID]model.Domain
	domainNames map[string]model.DomainID
	dnsChecks   map[model.DomainID][]model.DNSCheck
	dkimKeys    map[model.DomainID][]model.DKIMKey

	suppressions map[model.SuppressionID]model.Suppression
	supIndex     map[supKey]model.SuppressionID

	messages map[model.MessageID]model.Message
	events   map[model.MessageID][]model.Event
	eventIDs map[model.EventID]struct{}

	idem map[idemKey]model.IdempotencyRecord

	audit   map[model.AuditEventID]model.AuditEvent
	auditBy map[model.OrgID][]model.AuditEventID

	outbox map[model.MessageID]model.OutboxEntry

	whEndpoints  map[model.WebhookEndpointID]model.WebhookEndpoint
	whDeliveries map[model.WebhookDeliveryID]model.WebhookDelivery

	// unmeteredMsgs and unmeteredEvents are the ledger rows MeterUsage has
	// not counted yet, in insertion order.
	unmeteredMsgs   []model.MessageID
	unmeteredEvents []model.Event
	usage           map[usageKey]model.UsageCounters

	// dnsConns is keyed by domain: one connection per domain.
	dnsConns map[model.DomainID]model.DNSConnection
	// dnsLeases are the apply leases, keyed by domain.
	dnsLeases map[model.DomainID]dnsLease
	// certificates are the per-domain TLS certificates, keyed by host.
	certificates map[string]model.Certificate

	// txBodyPurgeDays is the transactional body retention of the
	// organizations that set one (organizations.tx_body_purge_days); the
	// others use model.DefaultTxBodyPurgeDays.
	txBodyPurgeDays map[model.OrgID]int

	// purgedOrgs records each purged organization in purge order
	// (purged_organizations); done marks the ones whose external data is
	// removed.
	purgedOrgs map[model.OrgID]*purgeRecord
	purgeSeq   int

	// feedback holds the ingested reports (never changed once stored, so
	// a shallow clone is a copy); feedbackKeys their idempotency
	// keys. Rows are never changed in place, so a shallow clone is a copy.
	feedback     map[model.UUID]*feedbackEntry
	feedbackKeys map[feedbackKey]model.UUID

	// inbox is the inbox desired state (inbox.go).
	inbox inboxTables

	// sched holds the schedules and their time-zone slots (schedules.go).
	sched scheduleTables
	// campaignRows holds the campaigns and their recorded outcomes
	// (campaigns.go).
	campaignRows campaignTables
	// contactTables are the contacts, audiences and import jobs
	// (contacts.go).
	contactTables
	// templates holds the templates and their versions (templates.go).
	templates templateTables
	// billing holds the billing export ledger and customers (billing.go).
	billing billingTables
	// settings holds the settings catalog's values (settings.go).
	settings settingTables
	// claims holds the domain claims and disputes (claims.go).
	claims claimTables
	// credits holds the credit ledger (credits.go).
	credits creditTables
	// privacyExports are the data export jobs (privacy.go).
	privacyExports map[model.PrivacyExportID]model.PrivacyExport
}

type supKey struct {
	org    model.OrgID
	email  string
	stream model.Stream
}

type idemKey struct {
	org       model.OrgID
	operation string
	key       string
}

func newState() *state {
	return &state{
		orgs:         map[model.OrgID]model.Organization{},
		slugs:        map[string]model.OrgID{},
		creds:        map[model.CredentialID]model.Credential{},
		keyIDs:       map[string]model.CredentialID{},
		domains:      map[model.DomainID]model.Domain{},
		domainNames:  map[string]model.DomainID{},
		dnsChecks:    map[model.DomainID][]model.DNSCheck{},
		dkimKeys:     map[model.DomainID][]model.DKIMKey{},
		suppressions: map[model.SuppressionID]model.Suppression{},
		supIndex:     map[supKey]model.SuppressionID{},
		messages:     map[model.MessageID]model.Message{},
		events:       map[model.MessageID][]model.Event{},
		eventIDs:     map[model.EventID]struct{}{},
		idem:         map[idemKey]model.IdempotencyRecord{},
		audit:        map[model.AuditEventID]model.AuditEvent{},
		auditBy:      map[model.OrgID][]model.AuditEventID{},
		outbox:       map[model.MessageID]model.OutboxEntry{},
		whEndpoints:  map[model.WebhookEndpointID]model.WebhookEndpoint{},
		whDeliveries: map[model.WebhookDeliveryID]model.WebhookDelivery{},
		usage:        map[usageKey]model.UsageCounters{},
		dnsConns:     map[model.DomainID]model.DNSConnection{},
		certificates: map[string]model.Certificate{},
		dnsLeases:    map[model.DomainID]dnsLease{},

		txBodyPurgeDays: map[model.OrgID]int{},
		purgedOrgs:      map[model.OrgID]*purgeRecord{},
		feedback:        map[model.UUID]*feedbackEntry{},
		feedbackKeys:    map[feedbackKey]model.UUID{},
		inbox:           newInboxTables(),
		sched:           newScheduleTables(),
		campaignRows:    newCampaignTables(),
		contactTables:   newContactTables(),
		templates:       newTemplateTables(),
		billing:         newBillingTables(),
		settings:        newSettingTables(),
		claims:          newClaimTables(),
		credits:         newCreditTables(),
		privacyExports:  map[model.PrivacyExportID]model.PrivacyExport{},
	}
}

// locker is the subset of sync.RWMutex a view uses.
type locker interface {
	Lock()
	Unlock()
	RLock()
	RUnlock()
}

// noLock is the locker of a transaction view: InTenantTx already holds the
// store's write lock for the whole transaction.
type noLock struct{}

func (noLock) Lock()    {}
func (noLock) Unlock()  {}
func (noLock) RLock()   {}
func (noLock) RUnlock() {}

// view implements every store port over a state. The Store's own view locks
// a mutex per call; a transaction view is bound to one tenant and runs under
// the lock InTenantTx holds.
type view struct {
	*state
	mu locker
	// tenant binds a transaction view to one organization; empty outside a
	// transaction.
	tenant model.OrgID
	// done is set when the transaction of a transaction view has finished;
	// nil for the Store's own view.
	done *atomic.Bool
}

// Store implements every store port and the Transactor in memory.
type Store struct {
	view
	rw sync.RWMutex

	// egress is the platform egress inventory (not tenant data, never
	// part of a transaction).
	egress egressTable
}

var (
	_ ports.OrganizationStore  = (*Store)(nil)
	_ ports.CredentialStore    = (*Store)(nil)
	_ ports.DomainStore        = (*Store)(nil)
	_ ports.SuppressionStore   = (*Store)(nil)
	_ ports.MessageStore       = (*Store)(nil)
	_ ports.IdempotencyStore   = (*Store)(nil)
	_ ports.AuditStore         = (*Store)(nil)
	_ ports.OutboxStore        = (*Store)(nil)
	_ ports.WebhookStore       = (*Store)(nil)
	_ ports.UsageStore         = (*Store)(nil)
	_ ports.DNSConnectionStore = (*Store)(nil)
	_ ports.CertificateStore   = (*Store)(nil)
	_ ports.RetentionStore     = (*Store)(nil)
	_ ports.FeedbackStore      = (*Store)(nil)
	_ ports.InboxStore         = (*Store)(nil)
	_ ports.ScheduleStore      = (*Store)(nil)
	_ ports.ContactStore       = (*Store)(nil)
	_ ports.TemplateStore      = (*Store)(nil)
	_ ports.EgressStore        = (*Store)(nil)
	_ ports.Transactor         = (*Store)(nil)
	_ ports.Pinger             = (*Store)(nil)
)

// New returns an empty store.
func New() *Store {
	s := &Store{}
	s.view = view{state: newState(), mu: &s.rw}
	return s
}

// Stores returns the store as a ports.Stores set.
func (s *Store) Stores() ports.Stores { return s.stores() }

func (s *view) stores() ports.Stores {
	return ports.Stores{
		Organizations: s, Credentials: s, Domains: s, Suppressions: s,
		Messages: s, Idempotency: s, Audit: s, Outbox: s, Webhooks: s, Usage: s, DNSConnections: s, Certificates: s,
		Retention: s, Feedback: s, Inbox: s, Templates: s, Contacts: s, Schedules: s, Campaigns: s, OrganizationPurge: s,
		Billing: s, Settings: s, Disputes: s, Credits: s, Privacy: s,
	}
}

// Ping always succeeds unless ctx is done.
func (s *view) Ping(ctx context.Context) error { return s.live(ctx) }

// txKey marks a context derived inside InTenantTx of the store whose state
// is the value.
type txKey struct{}

// live checks that the call may proceed: ctx is not done, a transaction
// view is still open, and the Store's own view is not called from inside one
// of its transactions (that would deadlock).
func (s *view) live(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	if s.done != nil && s.done.Load() {
		return model.Invalid("transaction", "the transaction has finished; its stores cannot be used")
	}
	if s.done == nil && ctx.Value(txKey{}) == s.state {
		return model.Invalid("transaction", "use the stores passed to the transaction function; transactions do not nest")
	}
	return nil
}

// scope binds tenant-scoped calls of a transaction view to its tenant.
func (s *view) scope(orgID model.OrgID) error {
	if s.tenant != "" && orgID != s.tenant {
		return notFound("organization")
	}
	return nil
}

func notFound(what string) error { return fmt.Errorf("memory: %s: %w", what, model.ErrNotFound) }
func conflict(what string) error { return fmt.Errorf("memory: %s: %w", what, model.ErrConflict) }

// sameTenant reports whether an entity owned by entityOrg may be written by a
// call for orgID.
func sameTenant(orgID, entityOrg model.OrgID) bool { return orgID != "" && entityOrg == orgID }

// requireOrg must be called with v.mu held.
func (s *view) requireOrg(id model.OrgID) error {
	if _, ok := s.orgs[id]; !ok {
		return notFound("organization")
	}
	return nil
}

func fold(email string) string { return strings.ToLower(email) }

// ---- pagination ----

// sortKey orders list items by time, then ID.
type sortKey struct {
	t  time.Time
	id string
}

func compareKeys(a, b sortKey) int {
	if c := a.t.Compare(b.t); c != 0 {
		return c
	}
	return cmp.Compare(a.id, b.id)
}

// encodeCursor encodes k losslessly: Unix seconds and nanoseconds are kept
// apart, because UnixNano is undefined outside the years 1678-2262.
func encodeCursor(k sortKey) string {
	raw := strconv.FormatInt(k.t.Unix(), 10) + "." + strconv.Itoa(k.t.Nanosecond()) + "|" + k.id
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeCursor(c string) (sortKey, error) {
	bad := model.Invalid("page_token", "malformed cursor")
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return sortKey{}, bad
	}
	ts, id, ok := strings.Cut(string(raw), "|")
	if !ok || id == "" {
		return sortKey{}, bad
	}
	secs, nanos, ok := strings.Cut(ts, ".")
	sec, serr := strconv.ParseInt(secs, 10, 64)
	nsec, nerr := strconv.ParseInt(nanos, 10, 64)
	if !ok || serr != nil || nerr != nil || nsec < 0 || nsec >= int64(time.Second) {
		return sortKey{}, bad
	}
	return sortKey{t: time.Unix(sec, nsec).UTC(), id: id}, nil
}

// requireTime reports ErrInvalid for a zero timestamp. Lists are ordered and
// paged by these timestamps, so every stored entity must have one.
func requireTime(field string, t time.Time) error {
	if t.IsZero() {
		return model.Invalid(field, "must be set")
	}
	return nil
}

// paginate sorts items (newest first when desc) and returns the page after
// the cursor.
func paginate[T any](items []T, key func(T) sortKey, desc bool, page model.PageRequest) (model.Page[T], error) {
	order := func(a, b T) int {
		c := compareKeys(key(a), key(b))
		if desc {
			return -c
		}
		return c
	}
	slices.SortFunc(items, order)
	start := 0
	if page.Cursor != "" {
		after, err := decodeCursor(page.Cursor)
		if err != nil {
			return model.Page[T]{}, err
		}
		start = len(items)
		for i, it := range items {
			c := compareKeys(key(it), after)
			if (desc && c < 0) || (!desc && c > 0) {
				start = i
				break
			}
		}
	}
	end := min(start+page.Limit(), len(items))
	out := model.Page[T]{Items: slices.Clone(items[start:end])}
	if out.Items == nil {
		out.Items = []T{}
	}
	if end < len(items) {
		out.NextCursor = encodeCursor(key(items[end-1]))
	}
	return out, nil
}
