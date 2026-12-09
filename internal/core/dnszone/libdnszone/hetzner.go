package libdnszone

import (
	"errors"
	"net/http"
	"strings"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/libdns/hetzner/v2"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Hetzner is the Hetzner Cloud DNS provider (api.hetzner.cloud, the zones
// API that replaced dns.hetzner.com). The customer creates a project API
// token with Read & Write permission in the project that holds the zone.
//
// The module builds its own HTTP client and falls back to the
// LIBDNS_HETZNER_TOKEN environment variable when the token is empty; the
// registry refuses an empty token before New, so that fallback is never
// reached. TXT values are split into quoted 255-byte strings, which the
// Hetzner API requires for long values such as DKIM keys.
func Hetzner() Factory {
	return Factory{
		Info: ports.DNSProviderInfo{
			Name: "hetzner", Title: "Hetzner",
			Fields: []ports.DNSCredentialField{{
				Name: "api_token", Required: true,
				Description: "A Hetzner Cloud project API token with Read & Write permission, from the project that holds the zone.",
			}},
		},
		New: func(c map[string]string, _ *http.Client) (Provider, error) {
			if c["api_token"] == "" {
				return nil, errors.New("hetzner: api_token is required")
			}
			return hetzner.New(c["api_token"]), nil
		},
		Classify:  classifyHetzner,
		EncodeTXT: QuoteTXT,
		DecodeTXT: UnquoteTXT,
	}
}

func classifyHetzner(err error) (model.DNSProviderErrorCode, bool) {
	var apiErr hcloud.Error
	if errors.As(err, &apiErr) {
		switch apiErr.Code {
		case hcloud.ErrorCodeUnauthorized, hcloud.ErrorCodeForbidden, hcloud.ErrorCodeTokenReadonly:
			return model.DNSErrAuth, true
		case hcloud.ErrorCodeNotFound:
			return model.DNSErrZoneNotFound, true
		case hcloud.ErrorCodeRateLimitExceeded:
			return model.DNSErrRateLimited, true
		case hcloud.ErrorCodeTimeout:
			return model.DNSErrTimeout, true
		case hcloud.ErrorCodeServiceError, hcloud.ErrorCodeServerError, hcloud.ErrorCodeMaintenance,
			hcloud.ErrorCodeResourceUnavailable, hcloud.ErrorCodeUnknownError, hcloud.ErrorCodeConflict, hcloud.ErrorCodeLocked:
			return model.DNSErrUnavailable, true
		default:
			return model.DNSErrRejected, true
		}
	}
	if strings.Contains(err.Error(), "not found at Hetzner") {
		return model.DNSErrZoneNotFound, true
	}
	return "", false
}

// maxTXTString is the longest character-string of a TXT record (RFC 1035).
const maxTXTString = 255

// QuoteTXT returns text as zone-file character-strings: quoted, at most 255
// bytes each, with '"' and '\' escaped.
func QuoteTXT(text string) string {
	var b strings.Builder
	for i := 0; i < len(text) || i == 0; i += maxTXTString {
		chunk := text[i:min(i+maxTXTString, len(text))]
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteByte('"')
		b.WriteString(strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(chunk))
		b.WriteByte('"')
	}
	return b.String()
}

// UnquoteTXT joins zone-file character-strings into one text. The Hetzner
// module strips the outer quotes, so they are optional. Text that is not
// quoted strings is returned unchanged.
func UnquoteTXT(raw string) string {
	text := strings.TrimSpace(raw)
	if !strings.HasPrefix(text, `"`) {
		text = `"` + text
	}
	if !strings.HasSuffix(text, `"`) || strings.HasSuffix(text, `\"`) || len(text) < 2 {
		text += `"`
	}
	var out strings.Builder
	for text = strings.TrimLeft(text, " "); text != ""; text = strings.TrimLeft(text, " ") {
		if text[0] != '"' {
			return raw
		}
		rest, ok := readQuoted(text[1:], &out)
		if !ok {
			return raw
		}
		text = rest
	}
	return out.String()
}

// readQuoted copies one quoted string's content (after its opening quote)
// to out and returns what follows the closing quote; ok is false when the
// string is not closed.
func readQuoted(s string, out *strings.Builder) (string, bool) {
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\' && i+1 < len(s):
			i++
			out.WriteByte(s[i])
		case c == '"':
			return s[i+1:], true
		default:
			out.WriteByte(c)
		}
	}
	return "", false
}
