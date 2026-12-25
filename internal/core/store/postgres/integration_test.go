//go:build integration

package postgres

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
	"github.com/meghrazchi/concord/internal/core/store/postgres/pgtest"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

var server *pgtest.Server

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

func TestMain(m *testing.M) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	s, err := pgtest.Start(ctx, func(ctx context.Context, dsn string) error { return Migrate(ctx, dsn, discard()) })
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	server = s
	code := m.Run()
	s.Close()
	os.Exit(code)
}

// newStore returns a Store over a fresh migrated database, connected as
// concord_app, and the database name.
func newStore(t *testing.T) (*Store, string) {
	t.Helper()
	db := server.NewDatabase(t)
	pool, err := OpenPool(t.Context(), PoolConfig{URL: server.AppDSN(db), MaxConns: 40, ApplicationName: "concord-test"})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return New(pool, Options{}), db
}

func TestContract(t *testing.T) {
	t.Parallel()
	porttest.RunAll(t, func(t *testing.T) (ports.Stores, ports.Transactor) {
		t.Helper()
		s, _ := newStore(t)
		stores := s.Stores()
		return stores, s
	})
}

// tenantTables are the tables with an org_id under the tenant_isolation
// policy.
var tenantTables = []string{
	"credentials", "domains", "dns_checks", "dkim_keys", "messages", "message_recipients",
	"message_events", "idempotency_keys", "audit_logs", "outbox_messages", "message_blobs",
	"webhook_endpoints", "webhook_deliveries", "org_members", "org_invitations", "usage_daily",
	"dns_provider_connections", "dns_apply_leases", "domain_certificates",
	"feedback_reports", "dmarc_report_rows", "tls_report_rows",
	"inbound_settings", "inbox_addresses", "mailboxes", "aliases", "inbound_routes", "app_passwords",
	"mailbox_data_requests", "mailbox_shares", "templates", "template_versions",
	"contacts", "audiences", "audience_members", "contact_import_jobs", "schedules", "schedule_slots",
	"campaigns", "campaign_recipients",
	"billing_exports", "billing_customers", "billing_payment_state",
	"organization_settings", "setting_overrides",
	"domain_claims", "domain_disputes", "credit_ledger",
	"org_sso_configs", "org_sso_logins",
}

// identityTenantTables have an org_id under the tenant_isolation policy but
// are not granted to concord_app at all: only concord_identity reaches them,
// through their identity_plane policy (OAuth grants, codes and tokens).
var identityTenantTables = []string{"oauth_grants", "oauth_codes", "oauth_tokens"}

// platformTables are the tables without org_id that concord_app is not
// granted at all (no row-level security): the identity tables, reached
// only by concord_identity, and the egress inventory, reached only
// through concord_platform's SECURITY DEFINER functions, and the purge
// records, reached only through concord_org_purger's.
var platformTables = []string{
	"identity_events", "user_recovery_codes", "user_sessions", "user_tokens", "users", "oauth_clients",
	"webauthn_credentials", "webauthn_challenges",
	"egress_ips", "ip_warmup_daily", "purged_organizations", "platform_settings", "billing_webhook_events",
}

func TestRowLevelSecurityIsForcedOnEveryTable(t *testing.T) {
	t.Parallel()
	_, db := newStore(t)
	super := pgtest.Pool(t, server.SuperDSN(db))
	rows, err := super.Query(t.Context(), `
		SELECT c.relname, c.relrowsecurity, c.relforcerowsecurity, pg_get_userbyid(c.relowner)
		FROM pg_class c
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p') AND c.relname <> 'goose_db_version'
		  AND c.relname <> ALL ($1::text[])
		ORDER BY c.relname`, platformTables)
	require.NoError(t, err)
	type table struct {
		name       string
		rls, force bool
		owner      string
	}
	tables, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (table, error) {
		var tb table
		return tb, r.Scan(&tb.name, &tb.rls, &tb.force, &tb.owner)
	})
	require.NoError(t, err)
	require.Len(t, tables, len(tenantTables)+len(identityTenantTables)+2,
		"tenant tables plus organizations and suppression_list")
	for _, tb := range tables {
		assert.True(t, tb.rls, "%s: ROW LEVEL SECURITY enabled", tb.name)
		assert.True(t, tb.force, "%s: ROW LEVEL SECURITY forced", tb.name)
		assert.Equal(t, "concord_migrator", tb.owner, "%s: owned by the migrator, not the app", tb.name)
	}
	for _, name := range append(slices.Clone(tenantTables), identityTenantTables...) {
		var n int
		require.NoError(t, super.QueryRow(t.Context(),
			`SELECT count(*) FROM pg_policies WHERE tablename = $1 AND policyname = 'tenant_isolation'`, name).Scan(&n))
		assert.Equal(t, 1, n, "%s: tenant_isolation policy", name)
	}
	var isSuper, bypass bool
	require.NoError(t, super.QueryRow(t.Context(),
		`SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = 'concord_app'`).Scan(&isSuper, &bypass))
	assert.False(t, isSuper)
	assert.False(t, bypass, "concord_app must not bypass row-level security")
	require.NoError(t, super.QueryRow(t.Context(),
		`SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = 'concord_platform'`).Scan(&bypass))
	assert.False(t, bypass, "concord_platform relies on narrow policies, not BYPASSRLS")
}

// seedTenant writes one row of every tenant table for a new organization.
func seedTenant(t *testing.T, store *Store) (model.OrgID, model.Message, model.Credential) {
	t.Helper()
	ctx := t.Context()
	stores := store.Stores()
	org := model.Organization{ID: model.NewOrgID(uuid7(t)), Name: "Org", CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	tag := strings.ToLower(string(org.ID)[len(org.ID)-12:]) // random part of the UUIDv7
	org.Slug = "org-" + tag
	require.NoError(t, stores.Organizations.CreateOrganization(ctx, org))
	cred := model.Credential{
		ID: model.NewCredentialID(uuid7(t)), OrgID: org.ID, Name: "k", Kind: model.CredentialLive,
		KeyID: tag, SecretHash: "h", Scopes: []model.Scope{model.ScopeSendTx}, CreatedAt: org.CreatedAt,
	}
	require.NoError(t, stores.Credentials.CreateCredential(ctx, org.ID, cred))
	dom := model.Domain{ID: model.NewDomainID(uuid7(t)), OrgID: org.ID, Name: tag + ".example", Status: model.DomainPending, CreatedAt: org.CreatedAt}
	require.NoError(t, stores.Domains.CreateDomain(ctx, org.ID, dom))
	require.NoError(t, stores.Domains.PutDNSChecks(ctx, org.ID, dom.ID, []model.DNSCheck{{Status: model.DNSCheckPending}}))
	require.NoError(t, stores.Domains.PutDKIMKey(ctx, org.ID, model.DKIMKey{
		OrgID: org.ID, DomainID: dom.ID, Selector: "s1",
		Algorithm: model.DKIMEd25519SHA256, PublicKey: []byte{1}, PrivateKeySealed: []byte{2}, Status: model.DKIMKeyActive, CreatedAt: org.CreatedAt,
	}))
	require.NoError(t, stores.Suppressions.AddSuppression(ctx, org.ID, model.Suppression{
		ID: model.NewSuppressionID(uuid7(t)), OrgID: org.ID,
		Email: "x@example.org", Reason: model.SuppressManual, CreatedAt: org.CreatedAt,
	}))
	msg := model.Message{
		ID: model.NewMessageID(uuid7(t)), OrgID: org.ID, Stream: model.StreamTransactional, Source: model.SourceREST,
		From: "a@" + dom.Name, Recipients: []model.Recipient{{Email: "r@example.org", Type: model.RecipientTo}}, CreatedAt: org.CreatedAt,
	}
	require.NoError(t, stores.Messages.CreateMessage(ctx, org.ID, msg))
	require.NoError(t, stores.Messages.AppendEvents(ctx, org.ID, []model.Event{{
		ID: model.NewEventID(uuid7(t)), OrgID: org.ID,
		MessageID: msg.ID, Type: model.EventSent, Recipient: "r@example.org", OccurredAt: org.CreatedAt,
	}}))
	_, _, err := stores.Idempotency.Reserve(ctx, org.ID, "SendMessage", "k", model.RequestHash{1}, org.CreatedAt, time.Hour)
	require.NoError(t, err)
	require.NoError(t, stores.Audit.AppendAudit(ctx, org.ID, model.AuditEvent{
		ID: model.NewAuditEventID(uuid7(t)), OrgID: org.ID,
		ActorType: model.ActorSystem, ActorID: "x", Action: "test", OccurredAt: org.CreatedAt,
	}))
	require.NoError(t, stores.Outbox.Enqueue(ctx, org.ID, model.OutboxEntry{OrgID: org.ID, MessageID: msg.ID, Stream: msg.Stream, CreatedAt: org.CreatedAt}))
	day := model.Day(org.CreatedAt)
	require.NoError(t, stores.Feedback.PutDMARCReport(ctx, org.ID, model.FeedbackReport{
		ID: uuid7(t), DomainID: dom.ID, Kind: model.ReportDMARC, ReportID: "r-" + tag, Reporter: "google.com",
		Begin: day, End: day.Add(24 * time.Hour), ReceivedAt: org.CreatedAt,
	}, []model.DMARCRow{{Day: day, SourceIP: netip.MustParseAddr("192.0.2.1"), Messages: 2, DMARCPass: 2, None: 2}}))
	require.NoError(t, stores.Feedback.PutTLSReport(ctx, org.ID, model.FeedbackReport{
		ID: uuid7(t), DomainID: dom.ID, Kind: model.ReportTLSRPT, ReportID: "t-" + tag, Reporter: "google.com",
		Begin: day, End: day.Add(24 * time.Hour), ReceivedAt: org.CreatedAt,
	}, []model.TLSRow{{Day: day, PolicyType: model.TLSPolicySTS, ResultType: model.TLSResultSuccess, Sessions: 9}}))
	hook := model.WebhookEndpoint{
		ID: model.NewWebhookEndpointID(uuid7(t)), OrgID: org.ID, URL: "https://hooks.example/" + tag,
		Events: []model.WebhookEventType{model.WebhookEmailSent}, SecretSealed: []byte{1}, Active: true, CreatedAt: org.CreatedAt,
	}
	require.NoError(t, stores.Webhooks.CreateWebhookEndpoint(ctx, org.ID, hook))
	require.NoError(t, stores.Webhooks.EnqueueWebhookDeliveries(ctx, org.ID, []model.WebhookDelivery{{
		ID: model.NewWebhookDeliveryID(uuid7(t)), OrgID: org.ID, EndpointID: hook.ID, EventID: model.NewEventID(uuid7(t)),
		EventType: model.WebhookEmailSent, Payload: []byte(`{"type":"email.sent"}`), Status: model.WebhookPending,
		CreatedAt: org.CreatedAt, NextRetryAt: org.CreatedAt,
	}}))
	require.NoError(t, stores.DNSConnections.CreateDNSConnection(ctx, org.ID, model.DNSConnection{
		ID: model.NewDNSConnectionID(uuid7(t)), OrgID: org.ID, DomainID: dom.ID, Provider: "cloudflare", Zone: dom.Name,
		CredentialsSealed: []byte{1}, Status: model.DNSConnectionActive, CreatedAt: org.CreatedAt,
	}))
	require.NoError(t, stores.DNSConnections.AcquireDNSApplyLease(ctx, org.ID, dom.ID, "seed", org.CreatedAt, time.Hour))
	seedInbox(t, stores, org.ID, dom, org.CreatedAt)
	seedSchedule(t, stores, dom, org.CreatedAt)
	require.NoError(t, stores.Certificates.WantCertificate(ctx, org.ID, dom.ID, "links."+dom.Name, model.CertificateTracking, org.CreatedAt))
	seedContacts(t, stores, org.ID, org.CreatedAt)
	seedCampaign(t, stores, dom, org.CreatedAt)
	seedTemplate := model.Template{
		ID: model.NewTemplateID(uuid7(t)), OrgID: org.ID, Slug: "tpl-" + tag, Name: "Receipt",
		Stream: model.StreamTransactional, CreatedAt: org.CreatedAt,
	}
	require.NoError(t, stores.Templates.CreateTemplate(ctx, org.ID, seedTemplate))
	_, err = stores.Templates.AddTemplateVersion(ctx, org.ID, model.TemplateVersion{
		ID: model.NewTemplateVersionID(uuid7(t)), OrgID: org.ID, TemplateID: seedTemplate.ID, Subject: "Hi",
		HTML: "<p>Hi {{ name }}</p>", PlainText: "Hi {{ name }}", RequiredVars: []string{"name"}, CreatedAt: org.CreatedAt,
	})
	require.NoError(t, err)
	ou, err := orgUUID(org.ID)
	require.NoError(t, err)
	require.NoError(t, TenantTx(ctx, store.pool, org.ID, 0, func(q *storedb.Queries) error {
		_, err := q.PutBlob(ctx, storedb.PutBlobParams{OrgID: ou, BlobKey: "k", Content: []byte("x"), SizeBytes: 1, CreatedAt: org.CreatedAt})
		return err
	}))
	// usage_daily: meter this organization's rows only.
	require.NoError(t, store.InTenantTx(ctx, org.ID, func(ctx context.Context, tx ports.Stores) error {
		_, err := tx.Usage.MeterUsage(ctx, org.CreatedAt, 100)
		return err
	}))
	// billing_exports and billing_customers: one reported day and the
	// provider reference.
	require.NoError(t, store.InTenantTx(ctx, org.ID, func(ctx context.Context, tx ports.Stores) error {
		if _, err := tx.Billing.RecordBillingExport(ctx, org.ID, model.BillingExport{
			Day: model.UTCDay(org.CreatedAt), Metric: model.BillingMetricRecipientsAccepted, Revision: 1, Quantity: 1,
			IdempotencyKey: "seed-" + tag, Provider: "memory", ExportedAt: org.CreatedAt,
		}); err != nil {
			return err
		}
		if err := tx.Billing.SetBillingCustomer(ctx, org.ID, "cus_"+tag, "memory", org.CreatedAt); err != nil {
			return err
		}
		return tx.Billing.PutBillingPaymentState(ctx, org.ID, model.BillingPaymentState{
			Status: model.PaymentStateGrace, FailedAt: org.CreatedAt, PreviousPlan: "starter",
		})
	}))
	// credit_ledger: one gift.
	require.NoError(t, store.InTenantTx(ctx, org.ID, func(ctx context.Context, tx ports.Stores) error {
		_, _, err := tx.Credits.AppendCreditEntry(ctx, org.ID, model.CreditEntry{
			ID: model.NewCreditEntryID(uuid7(t)), Kind: model.CreditGift, Amount: 100, ActorType: model.CreditActorStaff, Actor: "seed",
			Reason: "Seed gift", Ticket: "SEED-1", IdempotencyKey: "seed-" + tag, CreatedAt: org.CreatedAt,
		})
		return err
	}))
	// organization_settings and setting_overrides: one value and one staff
	// override of the organization.
	require.NoError(t, store.InTenantTx(ctx, org.ID, func(ctx context.Context, tx ports.Stores) error {
		if err := tx.Settings.PutOrganizationSetting(ctx, org.ID, model.OrgSetting{
			Key: "sending.daily_quota", Value: "500", UpdatedBy: "seed", UpdatedAt: org.CreatedAt,
		}); err != nil {
			return err
		}
		return tx.Settings.PutSettingOverride(ctx, org.ID, model.SettingOverride{
			Key: "sending.daily_quota", Value: "900", Reason: "seed", Ticket: "SEED-1", CreatedBy: "seed", CreatedAt: org.CreatedAt,
		})
	}))
	// domain_claims and domain_disputes: one claim on another organization's
	// name and one dispute of it.
	require.NoError(t, store.InTenantTx(ctx, org.ID, func(ctx context.Context, tx ports.Stores) error {
		if err := tx.Domains.CreateDomainClaim(ctx, org.ID, model.DomainClaim{
			ID: model.NewDomainID(uuid7(t)), OrgID: org.ID, Name: "claim-" + tag + ".example", Token: "claimtoken-" + tag + "-seed",
			CreatedAt: org.CreatedAt, ExpiresAt: org.CreatedAt.Add(time.Hour),
		}); err != nil {
			return err
		}
		return tx.Disputes.CreateDomainDispute(ctx, org.ID, model.DomainDispute{
			ID: model.NewDisputeID(uuid7(t)), OrgID: org.ID, Name: "dispute-" + tag + ".example", Contact: "seed contact",
			Token: "disputetoken-" + tag + "-seed", CreatedAt: org.CreatedAt,
		})
	}))
	return org.ID, msg, cred
}

// seedSchedule writes a recipient_tz schedule with one slot, which fills both
// schedules and schedule_slots.
func seedSchedule(t *testing.T, stores ports.Stores, dom model.Domain, now time.Time) {
	t.Helper()
	sched := model.Schedule{
		ID: model.NewScheduleID(uuid7(t)), OrgID: dom.OrgID, DomainID: dom.ID, Kind: model.ScheduleRecipientTZ, Timezone: "Europe/Berlin",
		LocalRunAt: time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC), NextRunAt: now.Add(time.Hour), Status: model.ScheduleActive,
		CreatedAt: now, UpdatedAt: now,
		Payload: model.SchedulePayload{
			From: "hello@" + dom.Name, Recipients: []model.ScheduleRecipient{{Email: "ana@example.com", Timezone: "Asia/Tokyo"}},
			Subject: "Hi", Text: "Body",
		},
	}
	slots := []model.ScheduleSlot{{Timezone: "Asia/Tokyo", DueAt: now.Add(time.Hour)}}
	require.NoError(t, stores.Schedules.CreateSchedule(t.Context(), dom.OrgID, sched, slots))
}

// seedContacts writes a contact, a static audience with that contact as its
// member and a queued import job.
func seedContacts(t *testing.T, stores ports.Stores, org model.OrgID, createdAt time.Time) {
	t.Helper()
	ctx := t.Context()
	contact := model.ContactUpsert{
		ID: model.NewContactID(uuid7(t)), Email: "contact-" + strings.ToLower(string(org)[len(org)-12:]) + "@example.org",
		Attributes: map[string]any{"plan": "free"}, Status: model.ContactSubscribed,
		Consent: model.Consent{Source: "api", At: createdAt}, At: createdAt,
	}
	_, err := stores.Contacts.UpsertContacts(ctx, org, []model.ContactUpsert{contact})
	require.NoError(t, err)
	audience := model.Audience{ID: model.NewAudienceID(uuid7(t)), OrgID: org, Name: "seed", Kind: model.AudienceStatic, CreatedAt: createdAt, UpdatedAt: createdAt}
	require.NoError(t, stores.Contacts.CreateAudience(ctx, org, audience))
	_, err = stores.Contacts.AddAudienceMembers(ctx, org, audience.ID, []model.ContactID{contact.ID}, createdAt)
	require.NoError(t, err)
	jobID := model.NewImportJobID(uuid7(t))
	require.NoError(t, stores.Contacts.CreateImportJob(ctx, org, model.ImportJob{
		ID: jobID, OrgID: org, Provenance: model.ProvenanceUnknown, BlobKey: "contact-imports/" + string(jobID) + ".csv", SizeBytes: 1, CreatedAt: createdAt,
	}))
}

// seedCampaign writes a campaign of an audience of its own and records one
// contact as sent, which fills both campaigns and campaign_recipients.
func seedCampaign(t *testing.T, stores ports.Stores, dom model.Domain, now time.Time) {
	t.Helper()
	ctx, org := t.Context(), dom.OrgID
	audience := model.Audience{ID: model.NewAudienceID(uuid7(t)), OrgID: org, Name: "campaign-seed", Kind: model.AudienceStatic, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, stores.Contacts.CreateAudience(ctx, org, audience))
	campaign := model.Campaign{
		ID: model.NewCampaignID(uuid7(t)), OrgID: org, DomainID: dom.ID, AudienceID: audience.ID, Name: "Seed", TemplateSlug: "seed",
		From: "news@" + dom.Name, Variables: map[string]any{"offer": "20%"}, Status: model.CampaignDraft, CreatedAt: now, UpdatedAt: now,
	}
	require.NoError(t, stores.Campaigns.CreateCampaign(ctx, org, campaign))
	_, err := stores.Campaigns.TransitionCampaign(ctx, org, campaign.ID, model.CampaignTransition{
		From: []model.CampaignStatus{model.CampaignDraft}, To: model.CampaignFanningOut, At: now, StartedAt: now,
	})
	require.NoError(t, err)
	_, err = stores.Campaigns.RecordCampaignBatch(ctx, org, campaign.ID, model.CampaignBatch{
		Recipients: []model.CampaignRecipient{{ContactID: model.NewContactID(uuid7(t)), Outcome: model.OutcomeSent}}, At: now,
	})
	require.NoError(t, err)
}

// seedMembers writes the identity plane's tenant rows of org (a member, an
// invitation and single sign-on) through concord_identity, the only role that writes them.
func seedMembers(t *testing.T, db string, org model.OrgID) {
	t.Helper()
	ctx := t.Context()
	pool, err := OpenPool(ctx, PoolConfig{URL: server.IdentityDSN(db), MaxConns: 2, ApplicationName: "concord-seed"})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	id := NewIdentityStore(pool, Options{})
	now := time.Now().UTC().Truncate(time.Microsecond)
	user := model.User{ID: model.NewUserID(uuid7(t)), Email: "member-" + strings.ToLower(string(org)[len(org)-12:]) + "@example.org", CreatedAt: now}
	require.NoError(t, id.CreateUser(ctx, user))
	require.NoError(t, id.AddMembership(ctx, model.Membership{OrgID: org, UserID: user.ID, Role: model.RoleOwner, CreatedAt: now}))
	require.NoError(t, id.CreateInvitation(ctx, model.Invitation{
		ID: model.NewInvitationID(uuid7(t)), OrgID: org, Email: "invitee@example.org", Role: model.RoleDeveloper,
		TokenHash: tokenHashOf(org), InvitedBy: user.ID, CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}))
	// org_sso_configs and org_sso_logins: a provider and one pending sign-in.
	require.NoError(t, id.PutSSOConfig(ctx, model.SSOConfig{
		OrgID: org, Issuer: "https://idp.example", ClientID: "client", ClientSecretSealed: []byte{1}, EmailDomain: "example.org",
		DefaultRole: model.RoleDeveloper, Enabled: true, UpdatedBy: user.ID, UpdatedAt: now,
	}))
	require.NoError(t, id.CreateSSOLogin(ctx, model.SSOLogin{
		StateHash: tokenHashOf(org), OrgID: org, Nonce: "nonce", CodeVerifier: "verifier-verifier-verifier-verifier-verifier",
		CreatedAt: now, ExpiresAt: now.Add(time.Hour),
	}))
}

// tokenHashOf returns a distinct 32-byte token hash per organization.
func tokenHashOf(org model.OrgID) []byte {
	sum := sha256.Sum256([]byte(org))
	return sum[:]
}

func TestAppRoleWithoutTenantSeesNoTenantRows(t *testing.T) {
	t.Parallel()
	s, db := newStore(t)
	org, _, _ := seedTenant(t, s)
	seedMembers(t, db, org)
	app := pgtest.Pool(t, server.AppDSN(db))
	for _, table := range append([]string{"organizations", "suppression_list"}, tenantTables...) {
		var n int
		require.NoError(t, app.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()).Scan(&n))
		assert.Zero(t, n, "%s: no tenant setting, no rows", table)
	}
	super := pgtest.Pool(t, server.SuperDSN(db))
	for _, table := range tenantTables {
		var n int
		require.NoError(t, super.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()).Scan(&n))
		assert.Positive(t, n, "%s: the seed wrote a row", table)
	}
}

// inTenant runs fn in a raw transaction of pool bound to org.
func inTenant(t *testing.T, pool *pgxpool.Pool, org model.OrgID, fn func(tx pgx.Tx) error) error {
	t.Helper()
	tx, err := pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	tenant, err := tenantSetting(org)
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), "SELECT set_config('app.current_org_id', $1, true)", tenant)
	require.NoError(t, err)
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(t.Context())
}

func TestRawSQLCannotCrossTenants(t *testing.T) {
	t.Parallel()
	store, db := newStore(t)
	orgA, msgA, credA := seedTenant(t, store)
	orgB, _, _ := seedTenant(t, store)
	seedMembers(t, db, orgA)
	seedMembers(t, db, orgB)
	app := pgtest.Pool(t, server.AppDSN(db))
	orgAUUID, err := orgUUID(orgA)
	require.NoError(t, err)
	credID, err := fromModel(credA.ID.UUID())
	require.NoError(t, err)
	msgID, err := fromModel(msgA.ID.UUID())
	require.NoError(t, err)

	require.NoError(t, inTenant(t, app, orgB, func(tx pgx.Tx) error {
		for _, table := range tenantTables {
			var n int
			require.NoError(t, tx.QueryRow(t.Context(),
				"SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()+" WHERE org_id = $1", orgAUUID).Scan(&n))
			assert.Zero(t, n, "%s: org B reads none of org A's rows, even when asking for them", table)
		}
		var n int
		require.NoError(t, tx.QueryRow(t.Context(), "SELECT count(*) FROM organizations").Scan(&n))
		assert.Equal(t, 1, n, "org B sees only its own organization row")
		tag, err := tx.Exec(t.Context(), "UPDATE credentials SET revoked_at = now() WHERE id = $1", credID)
		require.NoError(t, err)
		assert.Zero(t, tag.RowsAffected(), "org B cannot update org A's credential")
		tag, err = tx.Exec(t.Context(), "DELETE FROM messages WHERE id = $1", msgID)
		require.NoError(t, err)
		assert.Zero(t, tag.RowsAffected(), "org B cannot delete org A's message")
		return nil
	}))

	err = inTenant(t, app, orgB, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(),
			"INSERT INTO credentials (id, org_id, name, kind, key_id, secret_hash, created_at) VALUES (gen_random_uuid(), $1, 'x', 'live', 'forged', 'h', now())", orgAUUID)
		return err
	})
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "42501", pgErr.Code, "WITH CHECK rejects a row of another tenant")

	err = inTenant(t, app, orgB, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), "UPDATE audit_logs SET action = 'tampered'")
		return err
	})
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "42501", pgErr.Code, "audit_logs is append-only for concord_app")

	err = inTenant(t, app, orgB, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(),
			"INSERT INTO suppression_list (id, org_id, email, reason, created_at) VALUES (gen_random_uuid(), NULL, 'g@example.org', 'manual', now())")
		return err
	})
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "42501", pgErr.Code, "concord_app cannot write platform-wide suppressions directly")

	got, err := store.Stores().Credentials.GetCredential(t.Context(), orgA, credA.ID)
	require.NoError(t, err)
	assert.False(t, got.Revoked())
}

func TestMigrationsUpDownUp(t *testing.T) {
	t.Parallel()
	db := server.EmptyDatabase(t)
	dsn := server.MigratorDSN(db)
	ctx := t.Context()
	require.NoError(t, Migrate(ctx, dsn, discard()))
	require.NoError(t, Migrate(ctx, dsn, discard()), "idempotent when up to date")
	require.NoError(t, migrateDownTo(ctx, dsn, 0, discard()))
	super := pgtest.Pool(t, server.SuperDSN(db))
	var n int
	require.NoError(t, super.QueryRow(ctx,
		`SELECT count(*) FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind = 'r' AND relname <> 'goose_db_version'`).Scan(&n))
	assert.Zero(t, n, "down removes every table")
	require.NoError(t, Migrate(ctx, dsn, discard()))
	require.NoError(t, super.QueryRow(ctx,
		`SELECT count(*) FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind = 'r' AND relforcerowsecurity`).Scan(&n))
	assert.Equal(t, len(tenantTables)+len(identityTenantTables)+2, n)
}

// TestMigrateRefusesInvalidIndex covers a failed CREATE INDEX CONCURRENTLY:
// Migrate refuses to report success while the invalid leftover exists, and
// re-running 00004 replaces the leftover instead of skipping it.
func TestMigrateRefusesInvalidIndex(t *testing.T) {
	t.Parallel()
	db := server.EmptyDatabase(t)
	dsn := server.MigratorDSN(db)
	ctx := t.Context()
	require.NoError(t, Migrate(ctx, dsn, discard()))
	super := pgtest.Pool(t, server.SuperDSN(db))
	valid := func() bool {
		var ok bool
		require.NoError(t, super.QueryRow(ctx,
			`SELECT indisvalid FROM pg_index WHERE indexrelid = 'domains_next_check_idx'::regclass`).Scan(&ok))
		return ok
	}
	require.True(t, valid(), "every index is valid after migrate up")
	var invalid int
	require.NoError(t, super.QueryRow(ctx, `SELECT count(*) FROM pg_index WHERE NOT indisvalid`).Scan(&invalid))
	require.Zero(t, invalid)

	// What a lock or statement timeout during the concurrent build leaves.
	_, err := super.Exec(ctx, `UPDATE pg_index SET indisvalid = false WHERE indexrelid = 'domains_next_check_idx'::regclass`)
	require.NoError(t, err)
	err = Migrate(ctx, dsn, discard())
	require.ErrorIs(t, err, ErrInvalidIndex, "an up-to-date schema with an invalid index is not reported as migrated")
	assert.Contains(t, err.Error(), "domains_next_check_idx")

	// The retry of a failed 00004. Goose records nothing from the failed
	// migration on, so the schema is back at 3 with the invalid leftover of
	// the concurrent build still present; the later migrations are pending
	// too (goose refuses a gap below the current version).
	_, err = super.Exec(ctx, `UPDATE pg_index SET indisvalid = true WHERE indexrelid = 'domains_next_check_idx'::regclass`)
	require.NoError(t, err)
	require.NoError(t, migrateDownTo(ctx, dsn, 3, discard()))
	// The leftover belongs to the role that ran the build (only pg_index
	// needs the superuser).
	migrator := pgtest.Pool(t, dsn)
	_, err = migrator.Exec(ctx, `CREATE INDEX domains_next_check_idx ON domains (next_check_at NULLS FIRST, id)`)
	require.NoError(t, err)
	_, err = super.Exec(ctx, `UPDATE pg_index SET indisvalid = false WHERE indexrelid = 'domains_next_check_idx'::regclass`)
	require.NoError(t, err)
	require.NoError(t, Migrate(ctx, dsn, discard()))
	assert.True(t, valid(), "the retry rebuilds the index instead of skipping it")
}

func TestMigrateAsAppRoleFails(t *testing.T) {
	t.Parallel()
	err := Migrate(t.Context(), server.AppDSN(server.EmptyDatabase(t)), discard())
	require.Error(t, err, "concord_app cannot create the schema")
}

func TestTransactionMisuse(t *testing.T) {
	t.Parallel()
	store, _ := newStore(t)
	org, _, cred := seedTenant(t, store)
	ctx := t.Context()
	var leaked ports.Stores
	err := store.InTenantTx(ctx, org, func(ctx context.Context, tx ports.Stores) error {
		leaked = tx
		require.ErrorIs(t, store.InTenantTx(ctx, org, func(context.Context, ports.Stores) error { return nil }), model.ErrInvalid,
			"transactions do not nest")
		_, err := store.Stores().Credentials.GetCredential(ctx, org, cred.ID)
		require.ErrorIs(t, err, model.ErrInvalid, "the Store's own stores are refused inside a transaction")

		dup := cred
		require.ErrorIs(t, tx.Credentials.CreateCredential(ctx, org, dup), model.ErrConflict)
		got, err := tx.Credentials.GetCredential(ctx, org, cred.ID)
		require.NoError(t, err, "a failed write leaves the transaction usable (savepoint)")
		assert.Equal(t, cred.ID, got.ID)
		return nil
	})
	require.NoError(t, err)
	_, err = leaked.Credentials.GetCredential(ctx, org, cred.ID)
	require.ErrorIs(t, err, model.ErrInvalid, "stores of a finished transaction are refused")

	require.ErrorIs(t, store.InTenantTx(ctx, "org_bad", func(context.Context, ports.Stores) error { return nil }), model.ErrInvalid)
}

func TestPingAndUnavailable(t *testing.T) {
	t.Parallel()
	s, _ := newStore(t)
	require.NoError(t, s.Ping(t.Context()))
	s.pool.Close()
	require.Error(t, s.Ping(t.Context()))
	_, err := s.Stores().Organizations.GetOrganization(t.Context(), model.NewOrgID(uuid7(t)))
	require.Error(t, err)
}

func TestStatementTimeoutIsUnavailable(t *testing.T) {
	t.Parallel()
	_, db := newStore(t)
	pool, err := OpenPool(t.Context(), PoolConfig{URL: server.AppDSN(db), StatementTimeout: 50 * time.Millisecond})
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(t.Context(), "SELECT pg_sleep(1)")
	require.ErrorIs(t, mapErr("sleep", err), model.ErrUnavailable)
}

func TestWebhookTablesAreTenantScoped(t *testing.T) {
	t.Parallel()
	store, db := newStore(t)
	orgA, _, _ := seedTenant(t, store)
	orgB, _, _ := seedTenant(t, store)
	app := pgtest.Pool(t, server.AppDSN(db))
	a, err := orgUUID(orgA)
	require.NoError(t, err)
	require.NoError(t, inTenant(t, app, orgB, func(tx pgx.Tx) error {
		tag, err := tx.Exec(t.Context(), "UPDATE webhook_endpoints SET is_active = false WHERE org_id = $1", a)
		require.NoError(t, err)
		assert.Zero(t, tag.RowsAffected(), "org B cannot disable org A's endpoint")
		tag, err = tx.Exec(t.Context(), "DELETE FROM webhook_deliveries WHERE org_id = $1", a)
		require.NoError(t, err)
		assert.Zero(t, tag.RowsAffected(), "org B cannot delete org A's deliveries")
		rows, err := tx.Query(t.Context(),
			"SELECT org_id FROM concord_claim_webhook_deliveries(now() + interval '1 day', now() + interval '2 days', 100)")
		require.NoError(t, err)
		orgs, err := pgx.CollectRows(rows, pgx.RowTo[[16]byte])
		require.NoError(t, err)
		require.Len(t, orgs, 1, "the claim inside a tenant transaction sees that tenant only")
		return nil
	}))
	// Without a tenant the dispatcher claims across organizations.
	claimed, err := store.Stores().Webhooks.ClaimWebhookDeliveries(t.Context(), time.Now().Add(72*time.Hour), time.Minute, 100)
	require.NoError(t, err)
	assert.Len(t, claimed, 2)
}

// TestDNSConnectionsAreTenantScoped checks that sealed provider
// credentials can be neither read nor rewritten across tenants, and that no
// platform role was granted the table (00009).
func TestDNSConnectionsAreTenantScoped(t *testing.T) {
	t.Parallel()
	s, db := newStore(t)
	orgA, _, _ := seedTenant(t, s)
	orgB, _, _ := seedTenant(t, s)
	app := pgtest.Pool(t, server.AppDSN(db))
	a, err := orgUUID(orgA)
	require.NoError(t, err)
	require.NoError(t, inTenant(t, app, orgB, func(tx pgx.Tx) error {
		var n int
		require.NoError(t, tx.QueryRow(t.Context(),
			"SELECT count(*) FROM dns_provider_connections WHERE org_id = $1", a).Scan(&n))
		assert.Zero(t, n, "org B reads none of org A's connections")
		tag, err := tx.Exec(t.Context(), "UPDATE dns_provider_connections SET credentials_enc = '\\x01' WHERE org_id = $1", a)
		require.NoError(t, err)
		assert.Zero(t, tag.RowsAffected(), "org B cannot replace org A's credentials")
		tag, err = tx.Exec(t.Context(), "DELETE FROM dns_provider_connections WHERE org_id = $1", a)
		require.NoError(t, err)
		assert.Zero(t, tag.RowsAffected(), "org B cannot delete org A's connection")
		return nil
	}))
	super := pgtest.Pool(t, server.SuperDSN(db))
	var grants int
	require.NoError(t, super.QueryRow(t.Context(),
		"SELECT count(*) FROM information_schema.role_table_grants WHERE table_name = 'dns_provider_connections' AND grantee = 'concord_platform'").Scan(&grants))
	assert.Zero(t, grants, "no platform role reaches the credentials")
}

// TestDomainClaimRoleIsNarrow checks that the cross-tenant domain claim
// (00003) widens nothing but the schedule: concord_platform may only move
// next_check_at, and concord_app still sees one tenant's domains.
func TestDomainClaimRoleIsNarrow(t *testing.T) {
	t.Parallel()
	store, db := newStore(t)
	orgA, _, _ := seedTenant(t, store)
	seedTenant(t, store)
	ctx := t.Context()
	super := pgtest.Pool(t, server.SuperDSN(db))

	tx, err := super.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	_, err = tx.Exec(ctx, `SET LOCAL ROLE concord_platform`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `UPDATE domains SET status = 'active'`)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "42501", pgErr.Code, "concord_platform may not change a domain's status")
	require.NoError(t, tx.Rollback(ctx))

	app := pgtest.Pool(t, server.AppDSN(db))
	var n int
	require.NoError(t, app.QueryRow(ctx, `SELECT count(*) FROM domains`).Scan(&n))
	assert.Zero(t, n, "concord_app without a tenant sees no domains")

	claimed, err := store.Stores().Domains.ClaimDomainChecks(ctx, time.Now(), time.Minute, time.Now().Add(-time.Hour), 10)
	require.NoError(t, err)
	assert.Len(t, claimed, 2, "the claim function spans tenants")
	_, err = store.Stores().Domains.GetDomain(ctx, orgA, claimed[0].ID)
	if claimed[0].OrgID != orgA {
		require.ErrorIs(t, err, model.ErrNotFound)
	}
}

// TestScheduleClaimRoleIsNarrow checks the cross-tenant claim of 00038:
// concord_platform may take a lease (status and the lease columns) and nothing
// else, concord_app without a tenant sees no schedules, and the claim function
// spans tenants.
func TestScheduleClaimRoleIsNarrow(t *testing.T) {
	t.Parallel()
	store, db := newStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	for range 2 {
		org, _, _ := seedTenant(t, store)
		domain := model.Domain{ID: model.NewDomainID(uuid7(t)), OrgID: org, Name: "sched-" + strings.ToLower(string(org)[len(org)-12:]) + ".example", Status: model.DomainPending, CreatedAt: now}
		require.NoError(t, store.Stores().Domains.CreateDomain(ctx, org, domain))
		require.NoError(t, store.Stores().Schedules.CreateSchedule(ctx, org, model.Schedule{
			ID: model.NewScheduleID(uuid7(t)), OrgID: org, DomainID: domain.ID, Kind: model.ScheduleOneOff, Timezone: "UTC",
			NextRunAt: now.Add(-time.Minute), Status: model.ScheduleActive, CreatedAt: now, UpdatedAt: now,
			Payload: model.SchedulePayload{From: "a@" + domain.Name, Recipients: []model.ScheduleRecipient{{Email: "b@example.com"}}, Subject: "s", Text: "t"},
		}, nil))
	}
	super := pgtest.Pool(t, server.SuperDSN(db))

	for name, statement := range map[string]string{
		"the payload":      `UPDATE schedules SET payload_json = '{}'`,
		"the next run":     `UPDATE schedules SET next_run_at = now()`,
		"the organization": `UPDATE schedules SET org_id = org_id`,
		"deleting a row":   `DELETE FROM schedules`,
	} {
		tx, err := super.Begin(ctx)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `SET LOCAL ROLE concord_platform`)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, statement)
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr, name)
		assert.Equal(t, "42501", pgErr.Code, "concord_platform may not change %s", name)
		require.NoError(t, tx.Rollback(ctx))
	}

	app := pgtest.Pool(t, server.AppDSN(db))
	var n int
	require.NoError(t, app.QueryRow(ctx, `SELECT count(*) FROM schedules`).Scan(&n))
	assert.Zero(t, n, "concord_app without a tenant sees no schedules")

	claims, err := store.Stores().Schedules.ClaimDueSchedules(ctx, now, time.Minute, 10)
	require.NoError(t, err)
	assert.Len(t, claims, 2, "the claim function spans tenants")
}

// seedInbox writes one row of every inbox table (00022, 00024, 00025) for dom.
func seedInbox(t *testing.T, stores ports.Stores, org model.OrgID, dom model.Domain, now time.Time) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, stores.Inbox.PutInboundSettings(ctx, org, model.InboundSettings{
		OrgID: org, DomainID: dom.ID, Enabled: true, Shard: model.DefaultShard, UpdatedAt: now,
	}))
	mailbox := model.Mailbox{
		ID: model.NewMailboxID(uuid7(t)), OrgID: org, DomainID: dom.ID, LocalPart: "ana", QuotaBytes: model.DefaultMailboxQuota,
		Active: true, Status: model.MailboxProvisioning, CreatedAt: now, UpdatedAt: now,
	}
	require.NoError(t, stores.Inbox.CreateMailbox(ctx, org, mailbox))
	require.NoError(t, stores.Inbox.CreateAppPassword(ctx, org, model.AppPassword{
		ID: model.NewAppPasswordID(uuid7(t)), OrgID: org, MailboxID: mailbox.ID, Label: "Phone", KeyID: "abcdefgh",
		SecretHash: "$argon2id$v=19$m=19456,t=2,p=1$c2FsdHNhbHRzYWx0$aGFzaGhhc2g", CreatedAt: now,
	}))
	_, err := stores.Inbox.CreateMailboxDataRequest(ctx, org, model.MailboxDataRequest{
		ID: model.NewMailboxDataRequestID(uuid7(t)), OrgID: org, DomainID: dom.ID, MailboxID: mailbox.ID,
		Kind: model.DataRequestExport, Status: model.DataRequestPending, RequestedBy: "key_seed", RequestedAt: now,
	})
	require.NoError(t, err)
	shared := model.Mailbox{
		ID: model.NewMailboxID(uuid7(t)), OrgID: org, DomainID: dom.ID, LocalPart: "support", QuotaBytes: model.DefaultMailboxQuota,
		Active: true, Status: model.MailboxProvisioning, CreatedAt: now, UpdatedAt: now,
	}
	require.NoError(t, stores.Inbox.CreateMailbox(ctx, org, shared))
	require.NoError(t, stores.Inbox.PutMailboxShare(ctx, org, model.MailboxShare{
		OrgID: org, DomainID: dom.ID, MailboxID: shared.ID, GranteeMailboxID: mailbox.ID, Rights: model.ShareRead, CreatedAt: now,
	}))
	require.NoError(t, stores.Inbox.CreateAlias(ctx, org, model.Alias{
		ID: model.NewAliasID(uuid7(t)), OrgID: org, DomainID: dom.ID, LocalPart: "sales",
		Targets: []string{"ana@" + dom.Name}, CreatedAt: now,
	}))
	require.NoError(t, stores.Inbox.CreateInboundRoute(ctx, org, model.InboundRoute{
		ID: model.NewInboundRouteID(uuid7(t)), OrgID: org, DomainID: dom.ID, Pattern: "reply+*",
		WebhookURL: "https://hooks.example/inbound", SecretSealed: []byte{1}, CreatedAt: now,
	}))
}

// TestInboxTablesAreTenantScoped checks that org B can neither read nor
// change org A's inbox rows through raw SQL, cannot claim an address on
// org A's domain, and that the cross-tenant domain list (00022) is the
// only platform path: concord_platform reads nothing of the inbox but the
// enablement columns, and inside a tenant transaction the function sees
// that tenant only.
func TestInboxTablesAreTenantScoped(t *testing.T) {
	t.Parallel()
	store, db := newStore(t)
	orgA, _, _ := seedTenant(t, store)
	orgB, _, _ := seedTenant(t, store)
	ctx := t.Context()
	app := pgtest.Pool(t, server.AppDSN(db))
	orgAUUID, err := orgUUID(orgA)
	require.NoError(t, err)
	var domA [16]byte
	super := pgtest.Pool(t, server.SuperDSN(db))
	require.NoError(t, super.QueryRow(ctx, "SELECT domain_id FROM inbound_settings WHERE org_id = $1", orgAUUID).Scan(&domA))

	require.NoError(t, inTenant(t, app, orgB, func(tx pgx.Tx) error {
		for _, table := range []string{"inbound_settings", "inbox_addresses", "mailboxes", "aliases", "inbound_routes", "app_passwords", "mailbox_data_requests", "mailbox_shares"} {
			var n int
			require.NoError(t, tx.QueryRow(ctx, "SELECT count(*) FROM "+pgx.Identifier{table}.Sanitize()+" WHERE org_id = $1", orgAUUID).Scan(&n))
			assert.Zero(t, n, "%s: org B reads none of org A's rows", table)
		}
		tag, err := tx.Exec(ctx, "UPDATE mailboxes SET quota_bytes = 1048576 WHERE org_id = $1", orgAUUID)
		require.NoError(t, err)
		assert.Zero(t, tag.RowsAffected(), "org B cannot change org A's mailbox")
		tag, err = tx.Exec(ctx, "UPDATE inbound_settings SET enabled = false WHERE org_id = $1", orgAUUID)
		require.NoError(t, err)
		assert.Zero(t, tag.RowsAffected(), "org B cannot disable org A's domain")
		tag, err = tx.Exec(ctx, "DELETE FROM inbound_routes WHERE org_id = $1", orgAUUID)
		require.NoError(t, err)
		assert.Zero(t, tag.RowsAffected(), "org B cannot delete org A's routes")
		tag, err = tx.Exec(ctx, "DELETE FROM inbox_addresses WHERE org_id = $1", orgAUUID)
		require.NoError(t, err)
		assert.Zero(t, tag.RowsAffected(), "org B cannot free org A's addresses")
		rows, err := tx.Query(ctx, "SELECT org_id FROM concord_inbound_domains('default', '00000000-0000-0000-0000-000000000000', 1000)")
		require.NoError(t, err)
		orgs, err := pgx.CollectRows(rows, pgx.RowTo[[16]byte])
		require.NoError(t, err)
		require.Len(t, orgs, 1, "the domain list inside a tenant transaction sees that tenant only")
		assert.NotEqual(t, [16]byte(orgAUUID), orgs[0])
		return nil
	}))

	// org B claiming an address on org A's domain fails the tenant-pinning
	// foreign key (or the WITH CHECK of its own org_id).
	err = inTenant(t, app, orgB, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "INSERT INTO inbox_addresses (org_id, domain_id, local_part, owner_kind, owner_id) VALUES ($1, $2, 'eve', 'alias', gen_random_uuid())", orgAUUID, domA)
		return err
	})
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, "42501", pgErr.Code, "WITH CHECK rejects a row of another tenant")

	// Without a tenant the reconciler's list spans organizations.
	all, err := store.Stores().Inbox.ListInboundDomains(ctx, model.DefaultShard, "", 1000)
	require.NoError(t, err)
	assert.Len(t, all, 2)

	var grants int
	require.NoError(t, super.QueryRow(ctx, `SELECT count(*) FROM information_schema.role_table_grants
		WHERE table_name IN ('mailboxes', 'aliases', 'inbound_routes', 'inbox_addresses') AND grantee = 'concord_platform'`).Scan(&grants))
	assert.Zero(t, grants, "no platform role reaches mailboxes, aliases, routes or their secrets")
	var cols []string
	rows, err := super.Query(ctx, `SELECT column_name FROM information_schema.column_privileges
		WHERE table_name = 'inbound_settings' AND grantee = 'concord_platform' AND privilege_type = 'SELECT' ORDER BY column_name`)
	require.NoError(t, err)
	cols, err = pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	assert.Equal(t, []string{"domain_id", "enabled", "org_id", "shard"}, cols)
	var updates int
	require.NoError(t, super.QueryRow(ctx, `SELECT count(*) FROM information_schema.role_table_grants
		WHERE table_name IN ('aliases', 'inbound_routes', 'inbox_addresses') AND grantee = 'concord_app' AND privilege_type = 'UPDATE'`).Scan(&updates))
	assert.Zero(t, updates, "aliases, routes and address claims never change once stored")
	var owner string
	var definer bool
	require.NoError(t, super.QueryRow(ctx,
		`SELECT pg_get_userbyid(proowner), prosecdef FROM pg_proc WHERE proname = 'concord_inbound_domains'`).Scan(&owner, &definer))
	assert.Equal(t, "concord_platform", owner)
	assert.True(t, definer, "SECURITY DEFINER")
}
