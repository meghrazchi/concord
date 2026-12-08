package domain

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestMTASTSPolicyFormat(t *testing.T) {
	t.Parallel()
	c := Config{MXHosts: []string{"MX1.Concord.Example.", "mx2.concord.example"}}.withDefaults()
	d := model.Domain{Name: "acme.com", Status: model.DomainActive, VerifiedAt: epoch}

	p := c.MTASTSPolicy(d, epoch.Add(time.Hour))
	assert.Equal(t, MTASTSModeTesting, p.Mode)
	assert.Equal(t, MTASTSTestingMaxAge, p.MaxAge)
	assert.Equal(t, "version: STSv1\r\nmode: testing\r\nmx: mx1.concord.example\r\nmx: mx2.concord.example\r\nmax_age: 86400\r\n", p.Text)
	assert.Equal(t, []string{"mx1.concord.example", "mx2.concord.example"}, p.MX)
	assert.Len(t, p.ID, 20)
	for _, r := range p.ID {
		assert.True(t, (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f'), "the id is alphanumeric (RFC 8461 §3.1)")
	}
	assert.Equal(t, p, c.MTASTSPolicy(d, epoch.Add(2*time.Hour)), "the policy and its id are stable while nothing changes")

	// After the testing period the policy enforces, and the id changes.
	e := c.MTASTSPolicy(d, epoch.Add(DefaultMTASTSEnforceAfter))
	assert.Equal(t, MTASTSModeEnforce, e.Mode)
	assert.Equal(t, MTASTSEnforceMaxAge, e.MaxAge)
	assert.Contains(t, e.Text, "mode: enforce\r\n")
	assert.Contains(t, e.Text, "max_age: 1209600\r\n")
	assert.NotEqual(t, p.ID, e.ID)

	// A different MX set is a different policy with a different id.
	other := Config{MXHosts: []string{"mx9.concord.example"}}.withDefaults().MTASTSPolicy(d, epoch)
	assert.NotEqual(t, p.ID, other.ID)

	// Never verified: always testing.
	pending := c.MTASTSPolicy(model.Domain{Name: "acme.com"}, epoch.Add(365*24*time.Hour))
	assert.Equal(t, MTASTSModeTesting, pending.Mode)

	// A configured enforcement delay replaces the default.
	quick := Config{MTASTSEnforceAfter: time.Hour}.withDefaults()
	assert.Equal(t, MTASTSModeEnforce, quick.MTASTSPolicy(d, epoch.Add(time.Hour)).Mode)
	assert.Equal(t, MTASTSModeTesting, quick.MTASTSPolicy(d, epoch.Add(59*time.Minute)).Mode)
}

func TestPlanCarriesThePolicyID(t *testing.T) {
	t.Parallel()
	c := Config{}.withDefaults()
	d := model.Domain{Name: "acme.com", Status: model.DomainActive, VerifiedAt: epoch}
	for _, now := range []time.Time{epoch, epoch.Add(DefaultMTASTSEnforceAfter)} {
		plan := c.Plan(d, nil, now)
		txt := find(t, plan, model.DNSMTASTS, model.DNSTypeTXT)
		assert.Equal(t, "_mta-sts.acme.com", txt.Name)
		assert.Equal(t, "v=STSv1; id="+c.MTASTSPolicy(d, now).ID, txt.Value)
		cname := find(t, plan, model.DNSMTASTS, model.DNSTypeCNAME)
		assert.Equal(t, "mta-sts.acme.com", cname.Name)
		assert.Equal(t, c.MTASTSHost, cname.Value)
	}
	before := find(t, c.Plan(d, nil, epoch), model.DNSMTASTS, model.DNSTypeTXT).Value
	after := find(t, c.Plan(d, nil, epoch.Add(DefaultMTASTSEnforceAfter)), model.DNSMTASTS, model.DNSTypeTXT).Value
	assert.NotEqual(t, before, after, "the published id changes when the policy changes")
}

func TestMTASTSMatches(t *testing.T) {
	t.Parallel()
	m := mtastsMatches("v=STSv1; id=abc123")
	assert.True(t, m("v=STSv1; id=abc123"))
	assert.True(t, m(" v=stsv1 ;id=abc123 "))
	assert.False(t, m("v=STSv1; id=abc124"))
	assert.False(t, m("v=STSv1"))
	assert.False(t, m("id=abc123"))
}

func TestMTASTSPolicyFor(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	d, plan := f.create(f.adminA, "acme.test")

	_, err := f.svc.MTASTSPolicyFor(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrNotFound, "a pending domain has no policy")

	f.publish(plan)
	_, _, err = f.svc.Verify(ctx, f.adminA, string(d.ID), "")
	require.NoError(t, err)
	p, err := f.svc.MTASTSPolicyFor(ctx, "acme.test")
	require.NoError(t, err)
	assert.Equal(t, MTASTSModeTesting, p.Mode)
	assert.Equal(t, f.svc.Config().MTASTSPolicy(f.domain(d.ID), f.clock.Now()), p)

	f.clock.Advance(DefaultMTASTSEnforceAfter)
	p, err = f.svc.MTASTSPolicyFor(ctx, "acme.test")
	require.NoError(t, err)
	assert.Equal(t, MTASTSModeEnforce, p.Mode)

	for _, name := range []string{"", "unknown.test", "ACME.test", "acme.test.", strings.Repeat("a", 300), "a b"} {
		_, err := f.svc.MTASTSPolicyFor(ctx, name)
		require.ErrorIs(t, err, model.ErrNotFound, name)
	}

	_, err = f.stores.Domains.UpdateDomainStatus(ctx, f.orgA, d.ID, model.DomainSuspended, f.clock.Now())
	require.NoError(t, err)
	_, err = f.svc.MTASTSPolicyFor(ctx, "acme.test")
	require.ErrorIs(t, err, model.ErrNotFound, "a suspended domain has no policy")
	_, err = f.stores.Domains.UpdateDomainStatus(ctx, f.orgA, d.ID, model.DomainDegradedDNS, f.clock.Now())
	require.NoError(t, err)
	_, err = f.svc.MTASTSPolicyFor(ctx, "acme.test")
	require.NoError(t, err, "a degraded domain keeps its policy")
}
