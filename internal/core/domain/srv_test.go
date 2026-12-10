package domain

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/resolver/static"
)

// srvPlan returns the SRV records of a plan as "name priority value".
func srvPlan(records []model.DNSRecord) []string {
	var out []string
	for _, rec := range records {
		if rec.Type == model.DNSTypeSRV {
			out = append(out, fmt.Sprintf("%s %d %s", rec.Name, rec.Priority, rec.Value))
		}
	}
	return out
}

func TestClientConfigRecordsHaveRFC6186SRVRecords(t *testing.T) {
	t.Parallel()
	records := DefaultConfig().clientConfigRecords(model.Domain{Name: "acme.test"})
	assert.Equal(t, []string{
		"_imaps._tcp.acme.test 0 1 993 imap.concord.example",
		"_pop3s._tcp.acme.test 0 1 995 pop.concord.example",
		"_submissions._tcp.acme.test 0 1 465 smtp.concord.example",
		"_submission._tcp.acme.test 0 1 587 smtp.concord.example",
		"_imap._tcp.acme.test 0 0 0 .",
		"_pop3._tcp.acme.test 0 0 0 .",
		"_autodiscover._tcp.acme.test 0 1 443 autoconfig.concord.example",
	}, srvPlan(records))
	for _, rec := range records {
		assert.Equal(t, model.DNSClientConfig, rec.Purpose, rec.Name)
		assert.False(t, rec.Required, rec.Name)
		assert.Equal(t, uint32(3600), rec.TTL, rec.Name)
	}
}

func TestClientConfigSRVRecordsFollowTheConfiguredHosts(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		config Config
		want   []string
	}{
		{"custom hosts", Config{IMAPHost: "mail.example.net", POP3Host: "mail.example.net", SubmissionHost: "send.example.net", AutoconfigHost: "ac.example.net", TTL: 60}, []string{
			"_imaps._tcp.acme.test 0 1 993 mail.example.net",
			"_pop3s._tcp.acme.test 0 1 995 mail.example.net",
			"_submissions._tcp.acme.test 0 1 465 send.example.net",
			"_submission._tcp.acme.test 0 1 587 send.example.net",
			"_imap._tcp.acme.test 0 0 0 .",
			"_pop3._tcp.acme.test 0 0 0 .",
			"_autodiscover._tcp.acme.test 0 1 443 ac.example.net",
		}},
		{"no IMAP host", Config{POP3Host: "pop.example.net", SubmissionHost: "send.example.net", AutoconfigHost: "ac.example.net"}, []string{
			"_pop3s._tcp.acme.test 0 1 995 pop.example.net",
			"_submissions._tcp.acme.test 0 1 465 send.example.net",
			"_submission._tcp.acme.test 0 1 587 send.example.net",
			"_pop3._tcp.acme.test 0 0 0 .",
			"_autodiscover._tcp.acme.test 0 1 443 ac.example.net",
		}},
		{"no POP3 host", Config{IMAPHost: "imap.example.net", SubmissionHost: "send.example.net", AutoconfigHost: "ac.example.net"}, []string{
			"_imaps._tcp.acme.test 0 1 993 imap.example.net",
			"_submissions._tcp.acme.test 0 1 465 send.example.net",
			"_submission._tcp.acme.test 0 1 587 send.example.net",
			"_imap._tcp.acme.test 0 0 0 .",
			"_autodiscover._tcp.acme.test 0 1 443 ac.example.net",
		}},
		{"no submission host", Config{IMAPHost: "imap.example.net", POP3Host: "pop.example.net", AutoconfigHost: "ac.example.net"}, []string{
			"_imaps._tcp.acme.test 0 1 993 imap.example.net",
			"_pop3s._tcp.acme.test 0 1 995 pop.example.net",
			"_imap._tcp.acme.test 0 0 0 .",
			"_pop3._tcp.acme.test 0 0 0 .",
			"_autodiscover._tcp.acme.test 0 1 443 ac.example.net",
		}},
		{"no autoconfig host", Config{IMAPHost: "imap.example.net", POP3Host: "pop.example.net", SubmissionHost: "send.example.net"}, []string{
			"_imaps._tcp.acme.test 0 1 993 imap.example.net",
			"_pop3s._tcp.acme.test 0 1 995 pop.example.net",
			"_submissions._tcp.acme.test 0 1 465 send.example.net",
			"_submission._tcp.acme.test 0 1 587 send.example.net",
			"_imap._tcp.acme.test 0 0 0 .",
			"_pop3._tcp.acme.test 0 0 0 .",
		}},
		{"no hosts at all", Config{}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, srvPlan(tt.config.clientConfigRecords(model.Domain{Name: "acme.test"})))
		})
	}
}

func TestSRVRecordsAreVerified(t *testing.T) {
	t.Parallel()
	const name = "_imaps._tcp.acme.test"
	want := model.DNSRecord{
		Purpose: model.DNSClientConfig, Type: model.DNSTypeSRV, Name: name,
		Value: "1 993 imap.concord.example", Priority: 0, TTL: 3600,
	}
	published := func(records ...model.SRV) func(*static.Resolver) {
		return func(r *static.Resolver) { r.SetSRV(name, records...) }
	}
	tests := []struct {
		name  string
		setup func(r *static.Resolver)
		want  model.DNSCheckStatus
	}{
		{"match", published(model.SRV{Target: "imap.concord.example", Weight: 1, Port: 993}), model.DNSCheckVerified},
		{"trailing dot and case", published(model.SRV{Target: "IMAP.Concord.Example.", Weight: 1, Port: 993}), model.DNSCheckVerified},
		{"one of several records matches", published(
			model.SRV{Target: "other.example", Priority: 5, Weight: 1, Port: 993},
			model.SRV{Target: "imap.concord.example", Weight: 1, Port: 993},
		), model.DNSCheckVerified},
		{"wrong port", published(model.SRV{Target: "imap.concord.example", Weight: 1, Port: 143}), model.DNSCheckMismatch},
		{"wrong target", published(model.SRV{Target: "imap.other.example", Weight: 1, Port: 993}), model.DNSCheckMismatch},
		{"wrong priority", published(model.SRV{Target: "imap.concord.example", Priority: 10, Weight: 1, Port: 993}), model.DNSCheckMismatch},
		{"wrong weight", published(model.SRV{Target: "imap.concord.example", Weight: 5, Port: 993}), model.DNSCheckMismatch},
		{"service switched off", published(model.SRV{Target: "."}), model.DNSCheckMismatch},
		{"missing", func(*static.Resolver) {}, model.DNSCheckMissing},
		{"lookup failure", func(r *static.Resolver) { r.SetError(name, model.ErrUnavailable) }, model.DNSCheckError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			resolver := static.New()
			tt.setup(resolver)
			check := newChecker(resolver, DefaultConfig(), epoch).check(t.Context(), want)
			assert.Equal(t, tt.want, check.Status)
			assert.Equal(t, want, check.Record)
			if tt.want == model.DNSCheckVerified {
				assert.Empty(t, check.Fix)
			} else {
				assert.NotEmpty(t, check.Fix)
			}
		})
	}
}

func TestSRVCheckReportsWhatWasFound(t *testing.T) {
	t.Parallel()
	resolver := static.New()
	resolver.SetSRV("_imaps._tcp.acme.test", model.SRV{Target: "Old.Example.", Priority: 2, Weight: 3, Port: 143})
	rec := model.DNSRecord{Type: model.DNSTypeSRV, Name: "_imaps._tcp.acme.test", Value: "1 993 imap.concord.example"}
	check := newChecker(resolver, DefaultConfig(), epoch).check(t.Context(), rec)
	assert.Equal(t, []string{"2 3 143 old.example"}, check.Observed)
	assert.Equal(t, `Add an SRV record at _imaps._tcp.acme.test with priority 0 and the value "1 993 imap.concord.example" (weight, port, target).`, check.Fix)
}

func TestNotOfferedSRVRecordsVerifyAgainstTheNullTarget(t *testing.T) {
	t.Parallel()
	rec := model.DNSRecord{Type: model.DNSTypeSRV, Name: "_imap._tcp.acme.test", Value: "0 0 ."}
	resolver := static.New()
	resolver.SetSRV(rec.Name, model.SRV{Target: "."})
	assert.Equal(t, model.DNSCheckVerified, newChecker(resolver, DefaultConfig(), epoch).check(t.Context(), rec).Status)
	resolver.SetSRV(rec.Name, model.SRV{Target: "imap.concord.example", Weight: 1, Port: 143})
	assert.Equal(t, model.DNSCheckMismatch, newChecker(resolver, DefaultConfig(), epoch).check(t.Context(), rec).Status,
		"a plain-text IMAP service is not what the plan says")
}

func TestSRVDriftKeepsTheDomainActive(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	fixture.svc.inbox = fixture.stores.Inbox
	reconciler := newReconciler(t, fixture)
	acme, _ := fixture.create(fixture.adminA, "acme.test")
	fixture.enableInbox(acme)
	_, plan, err := fixture.svc.GetDNSPlan(t.Context(), fixture.adminA, string(acme.ID))
	require.NoError(t, err)
	fixture.publish(plan)
	runOnce(t, reconciler, 1)
	require.Equal(t, model.DomainActive, fixture.domain(acme.ID).Status)
	srvStatus := func() model.DNSCheckStatus {
		checks, err := fixture.stores.Domains.ListDNSChecks(t.Context(), fixture.orgA, acme.ID)
		require.NoError(t, err)
		for _, check := range checks {
			if check.Record.Name == "_imaps._tcp.acme.test" {
				return check.Status
			}
		}
		t.Fatal("no _imaps._tcp check stored")
		return ""
	}
	require.Equal(t, model.DNSCheckVerified, srvStatus())

	// The customer changes the port: the check shows the drift, but the
	// optional record never degrades the domain.
	fixture.resolver.SetSRV("_imaps._tcp.acme.test", model.SRV{Target: "imap.concord.example", Weight: 1, Port: 143})
	fixture.clock.Advance(DefaultReconcileActiveInterval)
	runOnce(t, reconciler, 1)
	assert.Equal(t, model.DNSCheckMismatch, srvStatus())
	assert.Equal(t, model.DomainActive, fixture.domain(acme.ID).Status)

	// The record is deleted.
	fixture.resolver.SetSRV("_imaps._tcp.acme.test")
	fixture.clock.Advance(DefaultReconcileActiveInterval)
	runOnce(t, reconciler, 1)
	assert.Equal(t, model.DNSCheckMissing, srvStatus())
	assert.Equal(t, model.DomainActive, fixture.domain(acme.ID).Status)

	// Restored.
	fixture.publish(plan)
	fixture.clock.Advance(DefaultReconcileActiveInterval)
	runOnce(t, reconciler, 1)
	assert.Equal(t, model.DNSCheckVerified, srvStatus())
}

func TestApplyNeverPublishesSRVRecords(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	fixture.svc.inbox = fixture.stores.Inbox
	acme, _ := fixture.create(fixture.adminA, "acme.test")
	fixture.enableInbox(acme)
	_, plan, _, err := fixture.svc.ApplyPlan(t.Context(), acme.OrgID, acme.ID)
	require.NoError(t, err)
	diff := fixture.svc.Diff(t.Context(), plan, nil, nil)
	skipped := 0
	for _, change := range diff.Changes {
		if change.Record.Type == model.DNSTypeSRV {
			assert.Equal(t, model.DNSApplySkip, change.Action, change.Record.Name)
			skipped++
		}
	}
	assert.Equal(t, 7, skipped)
	for _, rec := range diff.Append {
		assert.NotEqual(t, model.DNSTypeSRV, rec.Type, "mail-client records are never published automatically")
	}
}
