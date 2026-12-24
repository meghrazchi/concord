package domain

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func TestCreate(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	domain, plan := fixture.create(fixture.adminA, " Acme.TEST. ")
	assert.Equal(t, "acme.test", domain.Name)
	assert.Equal(t, fixture.orgA, domain.OrgID)
	assert.Equal(t, model.DomainPending, domain.Status)
	assert.Equal(t, "c202612", domain.DKIMSelector)
	assert.Len(t, domain.VerifyToken, 32)
	assert.Equal(t, epoch, domain.CreatedAt)
	assert.Equal(t, "concord-verify="+domain.VerifyToken, find(t, plan, model.DNSOwnership, model.DNSTypeTXT).Value)

	keys, err := fixture.stores.Domains.ListDKIMKeys(ctx, fixture.orgA, domain.ID)
	require.NoError(t, err)
	require.Len(t, keys, 2)
	byAlg := map[model.DKIMAlgorithm]model.DKIMKey{}
	for _, k := range keys {
		byAlg[k.Algorithm] = k
		assert.Equal(t, model.DKIMKeyActive, k.Status)
		priv, err := fixture.keys.Decrypt(ctx, k.PrivateKeySealed, model.DKIMKeyAAD(fixture.orgA, domain.ID, k.Selector, k.Algorithm))
		require.NoError(t, err, "the private key is sealed bound to its owner")
		assert.NotEmpty(t, priv)
		_, err = fixture.keys.Decrypt(ctx, k.PrivateKeySealed, model.DKIMKeyAAD(fixture.orgB, domain.ID, k.Selector, k.Algorithm))
		require.ErrorIs(t, err, model.ErrInvalid)
	}
	assert.Equal(t, "c202612", byAlg[model.DKIMRSASHA256].Selector)
	assert.Equal(t, "c202612e", byAlg[model.DKIMEd25519SHA256].Selector)
	var dkim []string
	for _, r := range plan {
		if r.Purpose == model.DNSDKIM {
			dkim = append(dkim, r.Name+" "+r.Value)
		}
	}
	assert.Equal(t, []string{
		"c202612._domainkey.acme.test v=DKIM1; k=rsa; p=" + pubB64(byAlg[model.DKIMRSASHA256].PublicKey),
		"c202612e._domainkey.acme.test v=DKIM1; k=ed25519; p=" + pubB64(byAlg[model.DKIMEd25519SHA256].PublicKey),
	}, dkim)

	page, err := fixture.stores.Audit.ListAudit(ctx, fixture.orgA, model.AuditFilter{}, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, ActionCreate, page.Items[0].Action)

	got, gotPlan, err := fixture.svc.GetDNSPlan(ctx, fixture.adminA, string(domain.ID))
	require.NoError(t, err)
	assert.Equal(t, domain, got)
	assert.Equal(t, plan, gotPlan)

	_, _, err = fixture.svc.Create(ctx, fixture.adminA, CreateInput{Name: "acme.test"})
	require.ErrorIs(t, err, model.ErrConflict, "a name is unique; another organization claims an unverified one instead (claims_test.go)")
}

func TestCreateIdempotent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	in := CreateInput{Name: "acme.test", IdempotencyKey: "dom-1"}
	d1, plan1, err := f.svc.Create(ctx, f.adminA, in)
	require.NoError(t, err)
	d2, plan2, err := f.svc.Create(ctx, f.adminA, in)
	require.NoError(t, err)
	assert.Equal(t, d1, d2)
	assert.Equal(t, plan1, plan2)
	in.Name = "other.test"
	_, _, err = f.svc.Create(ctx, f.adminA, in)
	require.ErrorIs(t, err, model.ErrIdempotencyConflict)
}

// Adding a domain applies its defaults (ADR-032 point 4): ownership token,
// DKIM keys, the DNS plan with a DMARC p=none suggestion, tracking off. The same
// request twice leaves exactly the state of the first.
func TestCreateAppliesTheDomainDefaultsOnce(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	in := CreateInput{Name: "acme.test", IdempotencyKey: "dom-defaults"}
	for range 2 {
		domain, plan, err := fixture.svc.Create(ctx, fixture.adminA, in)
		require.NoError(t, err)
		assert.Equal(t, model.DomainPending, domain.Status)
		assert.NotEmpty(t, domain.VerifyToken)
		assert.False(t, domain.TrackingEnabled, "tracking is off until the customer turns it on")
		assert.False(t, domain.TrackingCertificateReady)
		assert.True(t, strings.HasPrefix(find(t, plan, model.DNSDMARC, model.DNSTypeTXT).Value, "v=DMARC1; p=none"), "the suggested DMARC policy only monitors")

		keys, err := fixture.stores.Domains.ListDKIMKeys(ctx, fixture.orgA, domain.ID)
		require.NoError(t, err)
		assert.Len(t, keys, 2, "one RSA and one Ed25519 key, never more")
		page, err := fixture.stores.Audit.ListAudit(ctx, fixture.orgA, model.AuditFilter{}, model.PageRequest{})
		require.NoError(t, err)
		assert.Len(t, page.Items, 1, "one audit event for the event")
	}
}

func TestCreateRejects(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	bound := fixture.adminA
	bound.DomainID = "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2V"
	readOnly := model.Principal{OrgID: fixture.orgA, Scopes: []model.Scope{model.ScopeDNSRead}}
	tests := []struct {
		name    string
		p       model.Principal
		domain  string
		wantErr error
	}{
		{"no principal", model.Principal{}, "acme.test", model.ErrUnauthenticated},
		{"no dns:write", readOnly, "acme.test", model.ErrPermissionDenied},
		{"bound key", bound, "acme.test", model.ErrPermissionDenied},
		{"public suffix", fixture.adminA, "co.uk", model.ErrInvalid},
		{"malformed", fixture.adminA, "acme..test", model.ErrInvalid},
		{"platform domain", fixture.adminA, "concord.example", model.ErrInvalid},
		{"platform subdomain", fixture.adminA, "evil.concord.example", model.ErrInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, _, err := fixture.svc.Create(t.Context(), tt.p, CreateInput{Name: tt.domain})
			require.ErrorIs(t, err, tt.wantErr)
		})
	}
}

func TestCreateFailures(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		opt     opt
		mutate  func(*Service)
		wantErr error
		msg     string
	}{
		{name: "no key manager", opt: func(d *Deps) { d.Keys = nil }, wantErr: model.ErrUnavailable},
		{name: "sealing fails", opt: func(d *Deps) { d.Keys = failingKeys{} }, wantErr: model.ErrUnavailable},
		{name: "key generation fails", opt: func(d *Deps) {
			d.KeyGen = func() ([]KeyPair, error) { return nil, model.ErrUnavailable }
		}, wantErr: model.ErrUnavailable},
		{name: "ids fail", mutate: func(s *Service) { s.ids = failingIDs{} }, msg: "new id"},
		{name: "randomness fails", mutate: func(s *Service) { s.random = failingReader{} }, msg: "verify token"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var opts []opt
			if tt.opt != nil {
				opts = append(opts, tt.opt)
			}
			f := newFixture(t, opts...)
			if tt.mutate != nil {
				tt.mutate(f.svc)
			}
			_, _, err := f.svc.Create(t.Context(), f.adminA, CreateInput{Name: "acme.test"})
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.ErrorContains(t, err, tt.msg)
			}
			page, err := f.stores.Domains.ListDomains(t.Context(), f.orgA, model.PageRequest{})
			require.NoError(t, err)
			assert.Empty(t, page.Items, "nothing is stored on failure")
		})
	}
}

func TestProvision(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	var d model.Domain
	err := fixture.mem.InTenantTx(ctx, fixture.orgA, func(ctx context.Context, tx ports.Stores) error {
		var err error
		d, err = fixture.svc.Provision(ctx, tx, fixture.orgA, "dev.acme.test", model.DomainActive)
		return err
	})
	require.NoError(t, err)
	assert.Equal(t, model.DomainActive, d.Status)
	assert.Equal(t, epoch, d.VerifiedAt)

	err = fixture.mem.InTenantTx(ctx, fixture.orgA, func(ctx context.Context, tx ports.Stores) error {
		_, err := fixture.svc.Provision(ctx, tx, fixture.orgA, "com", model.DomainActive)
		return err
	})
	require.ErrorIs(t, err, model.ErrInvalid)
	err = fixture.mem.InTenantTx(ctx, fixture.orgA, func(ctx context.Context, tx ports.Stores) error {
		_, err := fixture.svc.Provision(ctx, tx, fixture.orgA, "bad.acme.test", "bogus")
		return err
	})
	require.ErrorIs(t, err, model.ErrInvalid)

	fixture = newFixture(t, func(d *Deps) { d.Keys = nil })
	err = fixture.mem.InTenantTx(ctx, fixture.orgA, func(ctx context.Context, tx ports.Stores) error {
		_, err := fixture.svc.Provision(ctx, tx, fixture.orgA, "dev.acme.test", model.DomainActive)
		return err
	})
	require.ErrorIs(t, err, model.ErrUnavailable)
}

func TestGetAndList(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	acmeDomain, _ := fixture.create(fixture.adminA, "acme.test")
	fixture.clock.Advance(time.Second)
	acmeMailDomain, _ := fixture.create(fixture.adminA, "mail.acme.test")
	globexDomain, _ := fixture.create(fixture.adminB, "globex.test")

	got, err := fixture.svc.Get(ctx, fixture.adminA, string(acmeDomain.ID))
	require.NoError(t, err)
	assert.Equal(t, acmeDomain, got)

	page, err := fixture.svc.List(ctx, fixture.adminA, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	assert.Equal(t, acmeMailDomain.ID, page.Items[0].ID, "newest first")

	bound := fixture.adminA
	bound.DomainID = acmeDomain.ID
	page, err = fixture.svc.List(ctx, bound, model.PageRequest{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, acmeDomain.ID, page.Items[0].ID)
	_, err = fixture.svc.List(ctx, bound, model.PageRequest{Cursor: "x"})
	require.ErrorIs(t, err, model.ErrInvalid)
	ghost := fixture.adminA
	ghost.DomainID = globexDomain.ID
	page, err = fixture.svc.List(ctx, ghost, model.PageRequest{})
	require.NoError(t, err)
	assert.Empty(t, page.Items)

	readOnly := model.Principal{OrgID: fixture.orgA, Scopes: []model.Scope{model.ScopeSendTx}}
	tests := []struct {
		name    string
		p       model.Principal
		id      string
		wantErr error
	}{
		{"other tenant", fixture.adminB, string(acmeDomain.ID), model.ErrNotFound},
		{"outside binding", bound, string(acmeMailDomain.ID), model.ErrNotFound},
		{"malformed id", fixture.adminA, "dom_nope", model.ErrInvalid},
		{"missing scope", readOnly, string(acmeDomain.ID), model.ErrPermissionDenied},
		{"no principal", model.Principal{}, string(acmeDomain.ID), model.ErrUnauthenticated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := fixture.svc.Get(t.Context(), tt.p, tt.id)
			require.ErrorIs(t, err, tt.wantErr)
			_, _, err = fixture.svc.GetDNSPlan(t.Context(), tt.p, tt.id)
			require.ErrorIs(t, err, tt.wantErr)
		})
	}
	_, err = fixture.svc.List(ctx, readOnly, model.PageRequest{})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = fixture.svc.List(ctx, fixture.adminA, model.PageRequest{Cursor: "!!"})
	require.ErrorIs(t, err, model.ErrInvalid)
	assert.Equal(t, "spf.concord.example", fixture.svc.Config().SPFInclude)
}

func TestVerifyLifecycle(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	ctx := t.Context()
	domain, plan := fixture.create(fixture.adminA, "acme.test")

	got, checks, err := fixture.svc.Verify(ctx, fixture.adminA, string(domain.ID), "verify-1")
	require.NoError(t, err)
	assert.Equal(t, model.DomainPending, got.Status, "nothing is published yet")
	require.Len(t, checks, len(plan))
	for _, c := range checks {
		assert.Equal(t, model.DNSCheckMissing, c.Status, c.Record.Name)
		assert.NotEmpty(t, c.Fix)
		assert.Equal(t, epoch, c.CheckedAt)
	}
	assert.Equal(t, `Add a TXT record at _concord.acme.test with the value "concord-verify=`+domain.VerifyToken+`", or a CNAME record at _concord.acme.test with the value "`+domain.VerifyToken+`.verify.concord.example".`,
		checkOf(t, checks, model.DNSOwnership, model.DNSTypeTXT).Fix)
	assert.Equal(t, "Add an MX record at acme.test with priority 10 pointing to mx1.concord.example.", checks[6].Fix)

	fixture.publish(plan)
	fixture.clock.Advance(time.Minute)
	got, checks, err = fixture.svc.Verify(ctx, fixture.adminA, string(domain.ID), "")
	require.NoError(t, err)
	assert.Equal(t, model.DomainActive, got.Status)
	assert.Equal(t, epoch.Add(time.Minute), got.VerifiedAt)
	for _, c := range checks {
		assert.Equal(t, model.DNSCheckVerified, c.Status, c.Record.Name)
		assert.Empty(t, c.Fix)
	}
	stored, err := fixture.stores.Domains.ListDNSChecks(ctx, fixture.orgA, domain.ID)
	require.NoError(t, err)
	assert.Equal(t, checks, stored)

	// Drift: the DKIM key disappears.
	dkim := find(t, plan, model.DNSDKIM, model.DNSTypeTXT)
	fixture.resolver.SetTXT(dkim.Name, "v=DKIM1; k=rsa; p=AAAA")
	got, checks, err = fixture.svc.Verify(ctx, fixture.adminA, string(domain.ID), "")
	require.NoError(t, err)
	assert.Equal(t, model.DomainDegradedDNS, got.Status)
	c := checkOf(t, checks, model.DNSDKIM, model.DNSTypeTXT)
	assert.Equal(t, model.DNSCheckMismatch, c.Status)
	assert.Equal(t, []string{"v=DKIM1; k=rsa; p=AAAA"}, c.Observed)

	// Fixed, with the key split by a DNS console.
	fixture.resolver.SetTXT(dkim.Name, splitKey(dkim.Value))
	got, _, err = fixture.svc.Verify(ctx, fixture.adminA, string(domain.ID), "")
	require.NoError(t, err)
	assert.Equal(t, model.DomainActive, got.Status)
	assert.Equal(t, epoch.Add(time.Minute), got.VerifiedAt, "VerifiedAt keeps the first activation")

	// A temporary failure never degrades an active domain.
	fixture.resolver.SetError("_dmarc.acme.test", model.ErrUnavailable)
	got, checks, err = fixture.svc.Verify(ctx, fixture.adminA, string(domain.ID), "")
	require.NoError(t, err)
	assert.Equal(t, model.DomainActive, got.Status)
	assert.Equal(t, model.DNSCheckError, checkOf(t, checks, model.DNSDMARC, model.DNSTypeTXT).Status)

	page, err := fixture.stores.Audit.ListAudit(ctx, fixture.orgA, model.AuditFilter{}, model.PageRequest{})
	require.NoError(t, err)
	actions := make([]string, 0, len(page.Items))
	for _, e := range page.Items {
		actions = append(actions, e.Action)
	}
	assert.ElementsMatch(t, []string{
		ActionCreate, ActionVerify,
		ActionVerify, ActionStatusPrefix + "active", ActionVerify, ActionStatusPrefix + "degraded_dns", ActionVerify,
		ActionStatusPrefix + "active", ActionVerify,
	}, actions, "one create, five verifications and each transition")
}

func TestVerifyRejects(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	domain, _ := fixture.create(fixture.adminA, "acme.test")
	readOnly := model.Principal{OrgID: fixture.orgA, Scopes: []model.Scope{model.ScopeDNSRead}}
	tests := []struct {
		name    string
		p       model.Principal
		id      string
		key     string
		wantErr error
	}{
		{"other tenant", fixture.adminB, string(domain.ID), "", model.ErrNotFound},
		{"no dns:write", readOnly, string(domain.ID), "", model.ErrPermissionDenied},
		{"bad key", fixture.adminA, string(domain.ID), "a b", model.ErrInvalid},
		{"bad id", fixture.adminA, "x", "", model.ErrInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, _, err := fixture.svc.Verify(t.Context(), tt.p, tt.id, tt.key)
			require.ErrorIs(t, err, tt.wantErr)
		})
	}

	fixture = newFixture(t, func(d *Deps) { d.Resolver = nil })
	domain, _ = fixture.create(fixture.adminA, "acme.test")
	_, _, err := fixture.svc.Verify(t.Context(), fixture.adminA, string(domain.ID), "")
	require.ErrorIs(t, err, model.ErrUnavailable)

	fixture = newFixture(t)
	domain, _ = fixture.create(fixture.adminA, "acme.test")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = fixture.svc.Verify(ctx, fixture.adminA, string(domain.ID), "")
	require.ErrorIs(t, err, context.Canceled)
}

func TestVerifyRecordRules(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		purpose model.DNSRecordPurpose
		typ     model.DNSRecordType
		setup   func(f *fixture, d model.Domain)
		want    model.DNSCheckStatus
		fix     string
	}{
		{"spf missing among other txt", model.DNSSPF, model.DNSTypeTXT, func(f *fixture, d model.Domain) {
			f.resolver.SetTXT(d.Name, "google-site-verification=x")
		}, model.DNSCheckMissing, `Add a TXT record at acme.test with the value "v=spf1 include:spf.concord.example ~all".`},
		{"spf duplicated", model.DNSSPF, model.DNSTypeTXT, func(f *fixture, d model.Domain) {
			f.resolver.SetTXT(d.Name, "v=spf1 include:spf.concord.example -all", "v=spf1 mx -all")
		}, model.DNSCheckMismatch, "acme.test has 2 SPF records; a domain may have only one. Merge them into a single TXT record that contains include:spf.concord.example."},
		{"spf without include", model.DNSSPF, model.DNSTypeTXT, func(f *fixture, d model.Domain) {
			f.resolver.SetTXT(d.Name, "v=spf1 mx -all")
		}, model.DNSCheckMismatch, `Add include:spf.concord.example to the SPF record at acme.test, before the all mechanism: "v=spf1 mx include:spf.concord.example -all".`},
		{"spf syntax", model.DNSSPF, model.DNSTypeTXT, func(f *fixture, d model.Domain) {
			f.resolver.SetTXT(d.Name, "v=spf1 include:spf.concord.example bogus")
		}, model.DNSCheckMismatch, `The SPF record at acme.test is not valid SPF syntax. Replace it with "v=spf1 include:spf.concord.example ~all".`},
		{"spf pass all", model.DNSSPF, model.DNSTypeTXT, func(f *fixture, d model.Domain) {
			f.resolver.SetTXT(d.Name, "v=spf1 include:spf.concord.example +all")
		}, model.DNSCheckMismatch, "The SPF record at acme.test ends in +all, which lets anyone send as the domain. Use ~all or -all."},
		{"spf too many lookups", model.DNSSPF, model.DNSTypeTXT, func(f *fixture, d model.Domain) {
			f.resolver.SetTXT(d.Name, "v=spf1 a mx a:x.test mx:y.test exists:z.test ptr a:1.test a:2.test a:3.test a:4.test include:spf.concord.example -all")
		}, model.DNSCheckMismatch, "The SPF record at acme.test needs more than 10 DNS lookups (RFC 7208). Remove includes you no longer use or replace them with ip4:/ip6: ranges."},
		{"spf broken include", model.DNSSPF, model.DNSTypeTXT, func(f *fixture, d model.Domain) {
			f.resolver.SetTXT(d.Name, "v=spf1 include:gone.test include:spf.concord.example -all")
		}, model.DNSCheckMismatch, "The SPF record at acme.test includes a domain whose SPF record is missing, duplicated or invalid (spf: no SPF record at gone.test). Fix or remove that include."},
		{"spf include temporary failure", model.DNSSPF, model.DNSTypeTXT, func(f *fixture, d model.Domain) {
			f.resolver.SetTXT(d.Name, "v=spf1 include:spf.concord.example -all")
			f.resolver.SetError("spf.concord.example", model.ErrUnavailable)
		}, model.DNSCheckError, "A DNS lookup needed to evaluate the SPF record at acme.test failed temporarily. Verify again later."},
		{"spf ok", model.DNSSPF, model.DNSTypeTXT, func(f *fixture, d model.Domain) {
			f.resolver.SetTXT(d.Name, "v=spf1 include:spf.concord.example -all")
			f.resolver.SetTXT("spf.concord.example", "v=spf1 -all")
		}, model.DNSCheckVerified, ""},
		{"dmarc duplicated", model.DNSDMARC, model.DNSTypeTXT, func(f *fixture, _ model.Domain) {
			f.resolver.SetTXT("_dmarc.acme.test", "v=DMARC1; p=none", "v=DMARC1; p=reject")
		}, model.DNSCheckMismatch, `_dmarc.acme.test has 2 DMARC records; keep exactly one, for example "v=DMARC1; p=none; rua=mailto:dmarc@concord.example".`},
		{"dmarc without policy", model.DNSDMARC, model.DNSTypeTXT, func(f *fixture, _ model.Domain) {
			f.resolver.SetTXT("_dmarc.acme.test", "v=DMARC1; rua=mailto:x@acme.test")
		}, model.DNSCheckMismatch, `The DMARC record at _dmarc.acme.test needs a policy tag p=none, p=quarantine or p=reject, for example "v=DMARC1; p=none; rua=mailto:dmarc@concord.example".`},
		{"dmarc missing", model.DNSDMARC, model.DNSTypeTXT, func(f *fixture, _ model.Domain) {
			f.resolver.SetTXT("_dmarc.acme.test", "something else")
		}, model.DNSCheckMissing, `Add a TXT record at _dmarc.acme.test with the value "v=DMARC1; p=none; rua=mailto:dmarc@concord.example".`},
		{"dmarc reject ok", model.DNSDMARC, model.DNSTypeTXT, func(f *fixture, _ model.Domain) {
			f.resolver.SetTXT("_dmarc.acme.test", "v=DMARC1; p=Reject; adkim=s")
		}, model.DNSCheckVerified, ""},
		{"return path wrong target", model.DNSReturnPath, model.DNSTypeCNAME, func(f *fixture, _ model.Domain) {
			f.resolver.SetCNAME("bounce.acme.test", "bounce.other.example")
		}, model.DNSCheckMismatch, `Change the CNAME record at bounce.acme.test to the value "bounce.concord.example".`},
		{"return path ok with dot", model.DNSReturnPath, model.DNSTypeCNAME, func(f *fixture, _ model.Domain) {
			f.resolver.SetCNAME("bounce.acme.test", "Bounce.Concord.Example.")
		}, model.DNSCheckVerified, ""},
		{"return path through a platform cname chain", model.DNSReturnPath, model.DNSTypeCNAME, func(f *fixture, _ model.Domain) {
			// A chain-following resolver reports the end of both chains.
			f.resolver.SetCNAME("bounce.acme.test", "lb-1.concord.example.")
			f.resolver.SetCNAME("bounce.concord.example", "LB-1.concord.example")
		}, model.DNSCheckVerified, ""},
		{"return path to another chain end", model.DNSReturnPath, model.DNSTypeCNAME, func(f *fixture, _ model.Domain) {
			f.resolver.SetCNAME("bounce.acme.test", "lb-2.concord.example")
			f.resolver.SetCNAME("bounce.concord.example", "lb-1.concord.example")
		}, model.DNSCheckMismatch, `Change the CNAME record at bounce.acme.test to the value "bounce.concord.example".`},
		{"mx elsewhere", model.DNSMX, model.DNSTypeMX, func(f *fixture, d model.Domain) {
			f.resolver.SetMX(d.Name, model.MX{Host: "aspmx.l.google.com", Preference: 1})
		}, model.DNSCheckMismatch, "Add an MX record at acme.test with priority 10 pointing to mx1.concord.example."},
		{"ownership wrong token", model.DNSOwnership, model.DNSTypeTXT, func(f *fixture, _ model.Domain) {
			f.resolver.SetTXT("_concord.acme.test", "concord-verify=wrong")
		}, model.DNSCheckMismatch, ""},
		{"dkim ed25519 published as rsa", model.DNSDKIM, model.DNSTypeTXT, func(f *fixture, d model.Domain) {
			keys, _ := f.stores.Domains.ListDKIMKeys(f.t.Context(), d.OrgID, d.ID)
			f.resolver.SetTXT("c202612._domainkey.acme.test", "v=DKIM1; k=ed25519; p="+pubB64(keys[0].PublicKey))
		}, model.DNSCheckMismatch, ""},
		{"dkim without k tag", model.DNSDKIM, model.DNSTypeTXT, func(f *fixture, d model.Domain) {
			keys, _ := f.stores.Domains.ListDKIMKeys(f.t.Context(), d.OrgID, d.ID)
			for _, k := range keys {
				if k.Algorithm == model.DKIMRSASHA256 {
					f.resolver.SetTXT("c202612._domainkey.acme.test", "v=DKIM1; p="+pubB64(k.PublicKey))
				}
			}
		}, model.DNSCheckVerified, ""},
		{"mta-sts txt current id", model.DNSMTASTS, model.DNSTypeTXT, func(f *fixture, d model.Domain) {
			f.resolver.SetTXT("_mta-sts.acme.test", "v=STSv1;  id="+f.svc.Config().MTASTSPolicy(d, f.clock.Now()).ID+" ")
		}, model.DNSCheckVerified, ""},
		{"mta-sts txt stale id", model.DNSMTASTS, model.DNSTypeTXT, func(f *fixture, _ model.Domain) {
			f.resolver.SetTXT("_mta-sts.acme.test", "v=STSv1; id=1")
		}, model.DNSCheckMismatch, ""},
		{"mta-sts txt wrong version", model.DNSMTASTS, model.DNSTypeTXT, func(f *fixture, d model.Domain) {
			f.resolver.SetTXT("_mta-sts.acme.test", "v=STSv2; id="+f.svc.Config().MTASTSPolicy(d, f.clock.Now()).ID)
		}, model.DNSCheckMismatch, ""},
		{"tls-rpt wrong", model.DNSTLSRPT, model.DNSTypeTXT, func(f *fixture, _ model.Domain) {
			f.resolver.SetTXT("_smtp._tls.acme.test", "v=TLSRPT")
		}, model.DNSCheckMismatch, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			d, _ := f.create(f.adminA, "acme.test")
			tt.setup(f, d)
			_, checks, err := f.svc.Verify(t.Context(), f.adminA, string(d.ID), "")
			require.NoError(t, err)
			c := checkOf(t, checks, tt.purpose, tt.typ)
			assert.Equal(t, tt.want, c.Status)
			if tt.fix != "" || tt.want == model.DNSCheckVerified {
				assert.Equal(t, tt.fix, c.Fix)
			} else {
				assert.NotEmpty(t, c.Fix)
			}
		})
	}
}

func TestNextStatus(t *testing.T) {
	t.Parallel()
	req := func(s model.DNSCheckStatus) model.DNSCheck {
		return model.DNSCheck{Record: model.DNSRecord{Required: true}, Status: s}
	}
	opt := model.DNSCheck{Record: model.DNSRecord{Required: false}, Status: model.DNSCheckMissing}
	ok := []model.DNSCheck{req(model.DNSCheckVerified), opt}
	broken := []model.DNSCheck{req(model.DNSCheckVerified), req(model.DNSCheckMismatch)}
	flaky := []model.DNSCheck{req(model.DNSCheckVerified), req(model.DNSCheckError)}
	tests := []struct {
		from   model.DomainStatus
		checks []model.DNSCheck
		want   model.DomainStatus
	}{
		{model.DomainPending, ok, model.DomainActive},
		{model.DomainPending, broken, model.DomainPending},
		{model.DomainPending, flaky, model.DomainPending},
		{model.DomainActive, ok, model.DomainActive},
		{model.DomainActive, broken, model.DomainDegradedDNS},
		{model.DomainActive, flaky, model.DomainActive},
		{model.DomainDegradedDNS, ok, model.DomainActive},
		{model.DomainDegradedDNS, broken, model.DomainDegradedDNS},
		{model.DomainPaused, ok, model.DomainPaused},
		{model.DomainSuspended, ok, model.DomainSuspended},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, nextStatus(tt.from, tt.checks), "%s", tt.from)
	}
}

func TestNew(t *testing.T) {
	t.Parallel()
	_, err := New(Deps{})
	require.Error(t, err)
	keys, err := GenerateKeys()
	require.NoError(t, err)
	require.Len(t, keys, 2)
	assert.Equal(t, model.DKIMRSASHA256, keys[0].Algorithm)
	assert.Len(t, keys[1].PublicKey, 32)
	assert.True(t, strings.HasPrefix(dkimValue(keys[1].Algorithm, keys[1].PublicKey), "v=DKIM1; k=ed25519; p="))
}
