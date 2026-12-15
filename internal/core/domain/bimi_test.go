package domain

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

const (
	bimiLogo        = "https://brand.example.com/logo.svg"
	bimiCertificate = "https://brand.example.com/vmc.pem"
)

func TestValidateBIMIURL(t *testing.T) {
	t.Parallel()
	const prefix = "https://brand.example.com/"
	tooLong := prefix + strings.Repeat("a", MaxBIMIURLLength)
	atLimit := prefix + strings.Repeat("a", MaxBIMIURLLength-len(prefix))
	valid := []string{
		bimiLogo,
		"https://cdn.brand.example.com/assets/logo.svg?v=2",
		"https://brand.github.io/logo.svg",
		"https://xn--bcher-kva.example.com/logo.svg",
		atLimit,
	}
	for _, raw := range valid {
		got, err := ValidateBIMIURL("bimi_logo_url", raw)
		require.NoError(t, err, raw)
		assert.Equal(t, raw, got, "a valid URL is returned unchanged")
	}

	invalid := map[string]string{
		"empty":             "",
		"http":              "http://brand.example.com/logo.svg",
		"no scheme":         "brand.example.com/logo.svg",
		"other scheme":      "ftp://brand.example.com/logo.svg",
		"no host":           "https:///logo.svg",
		"too long":          tooLong,
		"double quote":      `https://brand.example.com/"logo.svg`,
		"single quote":      "https://brand.example.com/'logo.svg",
		"semicolon":         "https://brand.example.com/logo.svg;a=https://evil.example/x",
		"backslash":         `https://brand.example.com/\logo.svg`,
		"space":             "https://brand.example.com/my logo.svg",
		"newline":           "https://brand.example.com/logo.svg\n",
		"non ascii":         "https://brand.example.com/logö.svg",
		"user info":         "https://user:pass@brand.example.com/logo.svg",
		"port":              "https://brand.example.com:8443/logo.svg",
		"fragment":          "https://brand.example.com/logo.svg#x",
		"ipv4":              "https://203.0.113.7/logo.svg",
		"ipv6":              "https://[2001:db8::1]/logo.svg",
		"localhost":         "https://localhost/logo.svg",
		"private tld":       "https://brand.local/logo.svg",
		"internal tld":      "https://assets.internal/logo.svg",
		"public suffix":     "https://co.uk/logo.svg",
		"single label host": "https://intranet/logo.svg",
	}
	for name, raw := range invalid {
		_, err := ValidateBIMIURL("bimi_logo_url", raw)
		var validation *model.ValidationError
		require.ErrorAs(t, err, &validation, name)
		assert.Equal(t, "bimi_logo_url", validation.Field, name)
		assert.NotContains(t, err.Error(), "brand.example", "the message does not echo the URL: %s", name)
	}
}

func TestBIMIValue(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "v=BIMI1; l=https://brand.example.com/logo.svg;", bimiValue(bimiLogo, ""))
	assert.Equal(t, "v=BIMI1; l=https://brand.example.com/logo.svg; a=https://brand.example.com/vmc.pem;", bimiValue(bimiLogo, bimiCertificate))
}

func TestBIMIMatches(t *testing.T) {
	t.Parallel()
	withCertificate := bimiMatches(bimiValue(bimiLogo, bimiCertificate))
	assert.True(t, withCertificate("v=BIMI1; l=https://brand.example.com/logo.svg; a=https://brand.example.com/vmc.pem"), "the final semicolon is optional")
	assert.True(t, withCertificate("V=bimi1;l=https://brand.example.com/logo.svg;a=https://brand.example.com/vmc.pem;"), "spacing and case of the version do not matter")
	assert.False(t, withCertificate("v=BIMI1; l=https://brand.example.com/logo.svg;"), "a missing certificate differs")
	assert.False(t, withCertificate("v=BIMI1; l=https://brand.example.com/other.svg; a=https://brand.example.com/vmc.pem"))
	assert.False(t, withCertificate("v=spf1 -all"))

	logoOnly := bimiMatches(bimiValue(bimiLogo, ""))
	assert.True(t, logoOnly("v=BIMI1; l=https://brand.example.com/logo.svg; a=;"), "an empty a= equals none")
	assert.False(t, logoOnly("v=BIMI1; l=https://brand.example.com/logo.svg; a=https://brand.example.com/vmc.pem"))
}

func TestBIMIWithholdReason(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		dmarc []string
		want  string // "" means enforced
	}{
		"quarantine":                 {[]string{"v=DMARC1; p=quarantine"}, ""},
		"reject":                     {[]string{"v=DMARC1; p=reject; rua=mailto:a@brand.example.com"}, ""},
		"reject, pct 100":            {[]string{"v=DMARC1; p=reject; pct=100"}, ""},
		"upper case policy":          {[]string{"v=DMARC1; p=REJECT"}, ""},
		"none":                       {[]string{"v=DMARC1; p=none"}, "p=none"},
		"no policy":                  {[]string{"v=DMARC1"}, "not enforced"},
		"partial pct":                {[]string{"v=DMARC1; p=reject; pct=50"}, "pct=50"},
		"not observed":               {nil, "not been verified"},
		"two records":                {[]string{"v=DMARC1; p=reject", "v=DMARC1; p=reject"}, "more than one"},
		"subdomain policy ignored":   {[]string{"v=DMARC1; p=reject; sp=none"}, ""},
		"policy of the organization": {[]string{"v=DMARC1; p=quarantine; pct=100"}, ""},
	}
	for name, tc := range cases {
		got := bimiWithholdReason(tc.dmarc)
		if tc.want == "" {
			assert.Empty(t, got, name)
		} else {
			assert.Contains(t, got, tc.want, name)
		}
	}
}

func (fix *fixture) setBIMI(id model.DomainID, update BIMISettings) (model.Domain, error) {
	return fix.svc.Update(fix.t.Context(), fix.adminA, string(id), Update{BIMI: update})
}

// verifyWithDMARC publishes the plan of d with dmarc as its DMARC record and
// verifies it, so the stored checks observe dmarc.
func (fix *fixture) verifyWithDMARC(d model.Domain, dmarc string) {
	fix.t.Helper()
	fix.publish(fix.fullPlan(d))
	fix.resolver.SetTXT("_dmarc."+d.Name, dmarc)
	_, _, err := fix.svc.Verify(fix.t.Context(), fix.adminA, string(d.ID), "")
	require.NoError(fix.t, err)
}

func hasBIMIRecord(plan []model.DNSRecord) bool {
	for _, rec := range plan {
		if rec.Purpose == model.DNSBIMI {
			return true
		}
	}
	return false
}

func TestBIMIPlanFollowsDMARCEnforcement(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	created, _ := fix.create(fix.adminA, "acme.example")

	assert.False(t, hasBIMIRecord(fix.fullPlan(created)), "no BIMI without a logo")
	notice, err := fix.svc.BIMINotice(t.Context(), created)
	require.NoError(t, err)
	assert.Empty(t, notice, "nothing to explain without a logo")

	got, err := fix.setBIMI(created.ID, BIMISettings{LogoURL: ptr(bimiLogo), CertificateURL: ptr(bimiCertificate)})
	require.NoError(t, err)
	assert.Equal(t, bimiLogo, got.BIMILogoURL)
	assert.Equal(t, bimiCertificate, got.BIMICertificateURL)
	assert.False(t, hasBIMIRecord(fix.fullPlan(got)), "withheld before DMARC is observed")
	notice, err = fix.svc.BIMINotice(t.Context(), got)
	require.NoError(t, err)
	assert.Contains(t, notice, "BIMI is withheld")
	assert.Contains(t, notice, "not been verified")

	fix.verifyWithDMARC(got, "v=DMARC1; p=none; rua=mailto:dmarc@concord.example")
	assert.False(t, hasBIMIRecord(fix.fullPlan(got)), "withheld at p=none")
	notice, err = fix.svc.BIMINotice(t.Context(), got)
	require.NoError(t, err)
	assert.Contains(t, notice, "p=none")

	fix.verifyWithDMARC(got, "v=DMARC1; p=reject; pct=50")
	notice, err = fix.svc.BIMINotice(t.Context(), got)
	require.NoError(t, err)
	assert.Contains(t, notice, "pct=50", "a partial policy does not count")

	fix.verifyWithDMARC(got, "v=DMARC1; p=reject; rua=mailto:dmarc@concord.example")
	plan := fix.fullPlan(got)
	rec := find(t, plan, model.DNSBIMI, model.DNSTypeTXT)
	assert.Equal(t, "default._bimi.acme.example", rec.Name)
	assert.Equal(t, "v=BIMI1; l=https://brand.example.com/logo.svg; a=https://brand.example.com/vmc.pem;", rec.Value)
	assert.False(t, rec.Required, "BIMI is optional: the domain verifies without it")
	notice, err = fix.svc.BIMINotice(t.Context(), got)
	require.NoError(t, err)
	assert.Empty(t, notice, "nothing is withheld once DMARC is enforced")

	fix.verifyWithDMARC(got, "v=DMARC1; p=quarantine")
	assert.True(t, hasBIMIRecord(fix.fullPlan(got)), "quarantine counts as enforced")
}

func TestBIMIDriftIsChecked(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	created, _ := fix.create(fix.adminA, "acme.example")
	updated, err := fix.setBIMI(created.ID, BIMISettings{LogoURL: ptr(bimiLogo)})
	require.NoError(t, err)
	fix.verifyWithDMARC(updated, "v=DMARC1; p=reject")

	verify := func() model.DNSCheck {
		_, checks, verifyErr := fix.svc.Verify(t.Context(), fix.adminA, string(created.ID), "")
		require.NoError(t, verifyErr)
		return checkOf(t, checks, model.DNSBIMI, model.DNSTypeTXT)
	}
	assert.Equal(t, model.DNSCheckMissing, verify().Status, "the plan has the record, DNS does not")

	fix.resolver.SetTXT("default._bimi.acme.example", "v=BIMI1; l=https://brand.example.com/old.svg;")
	chk := verify()
	assert.Equal(t, model.DNSCheckMismatch, chk.Status, "a different logo is drift")
	assert.NotEmpty(t, chk.Fix)

	fix.resolver.SetTXT("default._bimi.acme.example", "v=BIMI1; l=https://brand.example.com/logo.svg")
	assert.Equal(t, model.DNSCheckVerified, verify().Status)

	domain, err := fix.svc.Get(t.Context(), fix.adminA, string(created.ID))
	require.NoError(t, err)
	assert.NotEqual(t, model.DomainDegradedDNS, domain.Status, "an optional record never degrades the domain")
}

func TestUpdateBIMISettings(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	created, _ := fix.create(fix.adminA, "acme.example")

	got, err := fix.setBIMI(created.ID, BIMISettings{LogoURL: ptr(bimiLogo)})
	require.NoError(t, err)
	assert.Equal(t, bimiLogo, got.BIMILogoURL)
	assert.Empty(t, got.BIMICertificateURL)

	got, err = fix.setBIMI(created.ID, BIMISettings{CertificateURL: ptr(bimiCertificate)})
	require.NoError(t, err)
	assert.Equal(t, bimiLogo, got.BIMILogoURL, "an omitted URL is left alone")
	assert.Equal(t, bimiCertificate, got.BIMICertificateURL)

	got, err = fix.setBIMI(created.ID, BIMISettings{CertificateURL: ptr("")})
	require.NoError(t, err)
	assert.Empty(t, got.BIMICertificateURL, "an empty string removes the certificate")
	assert.Equal(t, bimiLogo, got.BIMILogoURL)

	_, err = fix.setBIMI(created.ID, BIMISettings{CertificateURL: ptr(bimiCertificate)})
	require.NoError(t, err)
	got, err = fix.setBIMI(created.ID, BIMISettings{LogoURL: ptr("")})
	require.NoError(t, err)
	assert.Empty(t, got.BIMILogoURL)
	assert.Empty(t, got.BIMICertificateURL, "removing the logo removes the certificate")

	again, err := fix.setBIMI(created.ID, BIMISettings{LogoURL: ptr("")})
	require.NoError(t, err, "repeating a removal changes nothing")
	assert.Equal(t, got, again)
}

func TestUpdateBIMIRejections(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	created, _ := fix.create(fix.adminA, "acme.example")
	other, _ := fix.create(fix.adminB, "globex.example")

	cases := map[string]struct {
		update BIMISettings
		field  string
	}{
		"http logo":                {BIMISettings{LogoURL: ptr("http://brand.example.com/logo.svg")}, "bimi_logo_url"},
		"private host":             {BIMISettings{LogoURL: ptr("https://10.0.0.1/logo.svg")}, "bimi_logo_url"},
		"bad certificate":          {BIMISettings{LogoURL: ptr(bimiLogo), CertificateURL: ptr("https://brand.example.com/a;b")}, "bimi_certificate_url"},
		"certificate without logo": {BIMISettings{CertificateURL: ptr(bimiCertificate)}, "bimi_certificate_url"},
	}
	for name, tc := range cases {
		_, err := fix.setBIMI(created.ID, tc.update)
		var validation *model.ValidationError
		require.ErrorAs(t, err, &validation, name)
		assert.Equal(t, tc.field, validation.Field, name)
	}
	stored, err := fix.svc.Get(t.Context(), fix.adminA, string(created.ID))
	require.NoError(t, err)
	assert.Empty(t, stored.BIMILogoURL, "a rejected change stores nothing")

	_, err = fix.setBIMI(other.ID, BIMISettings{LogoURL: ptr(bimiLogo)})
	require.ErrorIs(t, err, model.ErrNotFound, "another organization's domain does not exist")

	_, err = fix.svc.Update(t.Context(), fix.adminA, string(created.ID), Update{})
	require.ErrorIs(t, err, model.ErrInvalid, "an empty update is refused")

	readOnly := fix.adminA
	readOnly.Scopes = []model.Scope{model.ScopeDNSRead}
	_, err = fix.svc.Update(t.Context(), readOnly, string(created.ID), Update{BIMI: BIMISettings{LogoURL: ptr(bimiLogo)}})
	require.ErrorIs(t, err, model.ErrPermissionDenied, "changing BIMI needs dns:write")
}

func TestUpdateBIMIOfSuspendedDomainIsRefused(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	created, _ := fix.create(fix.adminA, "acme.example")
	_, err := fix.stores.Domains.UpdateDomainStatus(t.Context(), fix.orgA, created.ID, model.DomainSuspended, epoch)
	require.NoError(t, err)
	_, err = fix.setBIMI(created.ID, BIMISettings{LogoURL: ptr(bimiLogo)})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
}
