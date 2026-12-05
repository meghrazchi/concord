package domain

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/resolver/static"
)

// FuzzParseTags checks the DKIM/DMARC tag parser and the checks built on it
// over arbitrary TXT values published in customer DNS.
func FuzzParseTags(f *testing.F) {
	f.Add("v=DMARC1; p=reject; rua=mailto:d@acme.test")
	f.Add("v=DKIM1; k=ed25519; p=MCowBQYDK2VwAyEA")
	f.Add(";;=;P = x ; p=y;v")
	f.Add("v=DMARC1;\x00p=\xffnone")
	f.Fuzz(func(t *testing.T, txt string) {
		for k, v := range parseTags(txt) {
			require.NotEmpty(t, k)
			require.Equal(t, strings.ToLower(k), k, "names are lower-cased")
			require.Equal(t, strings.TrimSpace(k), k)
			require.Equal(t, strings.TrimSpace(v), v)
			require.NotContains(t, k+v, ";")
		}
		_ = dkimMatches("v=DKIM1; k=rsa; p=MIIB")(txt)
		_ = dkimMatches(txt)(txt)

		r := static.New()
		r.SetTXT("_dmarc.acme.test", txt)
		rec := model.DNSRecord{
			Purpose: model.DNSDMARC, Type: model.DNSTypeTXT, Name: "_dmarc.acme.test",
			Value: "v=DMARC1; p=none; rua=mailto:dmarc@concord.example", Required: true,
		}
		c := newChecker(r, Config{}, epoch).checkDMARC(t.Context(), rec)
		if c.Status != model.DNSCheckVerified {
			require.NotEmpty(t, c.Fix, "every failed check carries a fix")
		}
	})
}
