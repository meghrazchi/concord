package domain

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestOwnershipRecordAcceptsTheTXTOrTheCNAMEForm(t *testing.T) {
	t.Parallel()
	const zone = "verify.concord.example"
	tests := map[string]struct {
		publish func(fix *fixture, record model.DNSRecord, token string)
		status  model.DNSCheckStatus
	}{
		"nothing published": {func(*fixture, model.DNSRecord, string) {}, model.DNSCheckMissing},
		"TXT":               {func(fix *fixture, rec model.DNSRecord, _ string) { fix.resolver.SetTXT(rec.Name, rec.Value) }, model.DNSCheckVerified},
		"TXT among others": {func(fix *fixture, rec model.DNSRecord, _ string) {
			fix.resolver.SetTXT(rec.Name, "other", rec.Value)
		}, model.DNSCheckVerified},
		"wrong TXT": {func(fix *fixture, rec model.DNSRecord, _ string) {
			fix.resolver.SetTXT(rec.Name, "concord-verify=wrong")
		}, model.DNSCheckMismatch},
		"CNAME": {func(fix *fixture, rec model.DNSRecord, token string) {
			fix.resolver.SetCNAME(rec.Name, token+"."+zone)
		}, model.DNSCheckVerified},
		"CNAME with a dot": {func(fix *fixture, rec model.DNSRecord, token string) {
			fix.resolver.SetCNAME(rec.Name, token+"."+zone+".")
		}, model.DNSCheckVerified},
		"CNAME in upper case": {func(fix *fixture, rec model.DNSRecord, token string) {
			fix.resolver.SetCNAME(rec.Name, strings.ToUpper(token+"."+zone))
		}, model.DNSCheckVerified},
		"CNAME of another token": {func(fix *fixture, rec model.DNSRecord, _ string) {
			fix.resolver.SetCNAME(rec.Name, "othertoken."+zone)
		}, model.DNSCheckMismatch},
		"CNAME to another zone": {func(fix *fixture, rec model.DNSRecord, token string) {
			fix.resolver.SetCNAME(rec.Name, token+".verify.attacker.example")
		}, model.DNSCheckMismatch},
		"CNAME to the bare zone": {func(fix *fixture, rec model.DNSRecord, _ string) {
			fix.resolver.SetCNAME(rec.Name, zone)
		}, model.DNSCheckMismatch},
		"lookup failure": {func(fix *fixture, rec model.DNSRecord, _ string) {
			fix.resolver.SetError(rec.Name, model.ErrUnavailable)
		}, model.DNSCheckError},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fix := newFixture(t)
			domain, plan := fix.create(fix.adminA, "acme.test")
			record := ownershipRecord(t, plan)
			tc.publish(fix, record, domain.VerifyToken)

			_, checks, err := fix.svc.Verify(t.Context(), fix.adminA, string(domain.ID), "")
			require.NoError(t, err)
			check := checkOf(t, checks, model.DNSOwnership, model.DNSTypeTXT)
			assert.Equal(t, tc.status, check.Status)
			if tc.status != model.DNSCheckVerified && tc.status != model.DNSCheckError {
				assert.Contains(t, check.Fix, "CNAME record at _concord.acme.test with the value \""+domain.VerifyToken+"."+zone+"\"", "the fix names both forms")
				assert.Contains(t, check.Fix, "TXT record at _concord.acme.test")
			}
		})
	}
}

func TestOwnershipCNAMEZoneIsConfigurable(t *testing.T) {
	t.Parallel()
	fix := newFixture(t, func(d *Deps) { d.Config.OwnershipZone = "Proof.Example.Net." })
	domain, plan := fix.create(fix.adminA, "acme.test")
	fix.resolver.SetCNAME(ownershipRecord(t, plan).Name, domain.VerifyToken+".proof.example.net")
	_, checks, err := fix.svc.Verify(t.Context(), fix.adminA, string(domain.ID), "")
	require.NoError(t, err)
	assert.Equal(t, model.DNSCheckVerified, checkOf(t, checks, model.DNSOwnership, model.DNSTypeTXT).Status)
	assert.Equal(t, domain.VerifyToken+".proof.example.net", fix.svc.Config().OwnershipCNAMETarget(domain.VerifyToken))
}
