package domain

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

var update = flag.Bool("update", false, "rewrite golden files")

func TestPlanGolden(t *testing.T) {
	t.Parallel()
	domain := model.Domain{
		ID: "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2V", OrgID: "org_01JE5Z3W3Q8V7K2N4M6P8R0T2V", Name: "acme.com",
		Status: model.DomainPending, VerifyToken: "abcdefghijklmnopqrstuvwxyz234567", DKIMSelector: "c202612", CreatedAt: epoch,
	}
	keys := []model.DKIMKey{
		{Selector: "c202612", Algorithm: model.DKIMRSASHA256, PublicKey: bytes.Repeat([]byte{0x30}, 12), Status: model.DKIMKeyActive},
		{Selector: "c202612e", Algorithm: model.DKIMEd25519SHA256, PublicKey: bytes.Repeat([]byte{0x11}, 32), Status: model.DKIMKeyActive},
		{Selector: "c202609", Algorithm: model.DKIMRSASHA256, PublicKey: []byte{1, 2, 3}, Status: model.DKIMKeyRetired},
	}
	type goldenRecord struct {
		Purpose  string `json:"purpose"`
		Type     string `json:"type"`
		Name     string `json:"name"`
		Value    string `json:"value"`
		Priority uint16 `json:"priority"`
		TTL      uint32 `json:"ttl"`
		Required bool   `json:"required"`
	}
	plan := Config{}.withDefaults().Plan(domain, keys, epoch)
	records := make([]goldenRecord, 0, len(plan))
	for _, r := range plan {
		records = append(records, goldenRecord{string(r.Purpose), string(r.Type), r.Name, r.Value, r.Priority, r.TTL, r.Required})
	}
	got, err := json.MarshalIndent(records, "", "  ")
	require.NoError(t, err)
	got = append(got, '\n')
	path := filepath.Join("testdata", "plan.golden")
	if *update {
		require.NoError(t, os.WriteFile(path, got, 0o600))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(want), string(got))
}

func TestConfigDefaults(t *testing.T) {
	t.Parallel()
	c := Config{SPFInclude: "SPF.Example.Net.", MXHosts: []string{"in.example.net"}, TTL: 300}.withDefaults()
	assert.Equal(t, "spf.example.net", c.SPFInclude)
	assert.Equal(t, []string{"in.example.net"}, c.MXHosts)
	assert.Equal(t, uint32(300), c.TTL)
	assert.Equal(t, DefaultConfig().ReturnPathHost, c.ReturnPathHost)
	assert.Equal(t, DefaultConfig().DMARCRUA, c.DMARCRUA)
}

func TestPlanRotationSets(t *testing.T) {
	t.Parallel()
	domain := model.Domain{ID: "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2V", OrgID: "org_01JE5Z3W3Q8V7K2N4M6P8R0T2V", Name: "acme.com", VerifyToken: "abcdefghijklmnopqrstuvwxyz234567"}
	erasedAt := epoch
	keys := []model.DKIMKey{
		{Selector: "c202612", Algorithm: model.DKIMRSASHA256, PublicKey: []byte{1}, Status: model.DKIMKeyActive},
		{Selector: "c202703", Algorithm: model.DKIMRSASHA256, PublicKey: []byte{2}, Status: model.DKIMKeyPending},
		{Selector: "c202609", Algorithm: model.DKIMRSASHA256, PublicKey: []byte{3}, Status: model.DKIMKeyRetired},
		{Selector: "c202606", Algorithm: model.DKIMRSASHA256, PublicKey: []byte{4}, Status: model.DKIMKeyRetired, ErasedAt: erasedAt},
	}
	cfg := Config{}.withDefaults()
	required := map[string]bool{}
	for _, r := range cfg.Plan(domain, keys, epoch) {
		if r.Purpose == model.DNSDKIM {
			required[r.Name] = r.Required
		}
	}
	assert.Equal(t, map[string]bool{
		"c202612._domainkey.acme.com": true,
		"c202703._domainkey.acme.com": false,
		"c202609._domainkey.acme.com": false,
	}, required, "pending and retiring keys are published but not required; erased keys are gone")
	withdrawn := cfg.Withdrawn(domain, keys)
	require.Len(t, withdrawn, 1)
	assert.Equal(t, "c202606._domainkey.acme.com", withdrawn[0].Name)
	assert.Equal(t, dkimValue(model.DKIMRSASHA256, []byte{4}), withdrawn[0].Value)
}

// tokenAddresser is a ReportAddresser that appends the domain ID.
type tokenAddresser struct{}

func (tokenAddresser) Address(mailbox string, id model.DomainID) string {
	local, host, _ := strings.Cut(mailbox, "@")
	return local + "+" + string(id) + "@" + host
}

func TestPlanReportAddresses(t *testing.T) {
	t.Parallel()
	domain := model.Domain{ID: "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2V", OrgID: "org_01JE5Z3W3Q8V7K2N4M6P8R0T2V", Name: "acme.com", VerifyToken: "t"}
	cfg := Config{
		DMARCRUA: "mailto:dmarc@dmarc.concord.example", TLSRPTRUA: "mailto:tlsrpt@concord.example",
		ReportAddresses: tokenAddresser{},
	}.withDefaults()
	values := map[model.DNSRecordPurpose]string{}
	for _, r := range cfg.Plan(domain, nil, time.Unix(0, 0)) {
		if r.Purpose == model.DNSDMARC || r.Purpose == model.DNSTLSRPT {
			values[r.Purpose] = r.Value
		}
	}
	assert.Equal(t, "v=DMARC1; p=none; rua=mailto:dmarc+dom_01JE5Z3W3Q8V7K2N4M6P8R0T2V@dmarc.concord.example", values[model.DNSDMARC])
	assert.Equal(t, "v=TLSRPTv1; rua=mailto:tlsrpt+dom_01JE5Z3W3Q8V7K2N4M6P8R0T2V@concord.example", values[model.DNSTLSRPT])

	// A rua that is not a mailto URI is kept as configured.
	cfg.DMARCRUA = "https://reports.example/dmarc"
	assert.Equal(t, "https://reports.example/dmarc", cfg.reportURI(cfg.DMARCRUA, domain))
}
