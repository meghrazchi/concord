//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/emersion/go-msgauth/dkim"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// publishedDKIMKeys returns the DKIM public-key TXT records the core
// publishes for the stack's sending domain, keyed by their lower-case name
// (<selector>._domainkey.<domain>). The stack has no DNS zone for the
// development domain, so the core's own DNS plan is the zone: it is what a
// customer would publish, and what a receiver would find.
func publishedDKIMKeys(t *testing.T, stack env) map[string]string {
	t.Helper()
	code, body, _ := call(t, http.MethodGet, stack.api+"/v1/domains", stack.key, nil, nil)
	require.Equal(t, http.StatusOK, code, string(body))
	var domains struct {
		Data []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(body, &domains))
	domainID := ""
	for _, domain := range domains.Data {
		if strings.EqualFold(domain.Name, stack.domain) {
			domainID = domain.ID
		}
	}
	require.NotEmpty(t, domainID, "domain %s is not in the organization's domain list", stack.domain)

	code, body, _ = call(t, http.MethodGet, stack.api+"/v1/domains/"+domainID+"/dns-plan", stack.key, nil, nil)
	require.Equal(t, http.StatusOK, code, string(body))
	var plan struct {
		Records []struct {
			Purpose string `json:"purpose"`
			Type    string `json:"type"`
			Name    string `json:"name"`
			Value   string `json:"value"`
		} `json:"records"`
	}
	require.NoError(t, json.Unmarshal(body, &plan))
	keys := map[string]string{}
	for _, record := range plan.Records {
		if record.Purpose == "dkim" && strings.EqualFold(record.Type, "TXT") {
			keys[strings.ToLower(strings.TrimSuffix(record.Name, "."))] = record.Value
		}
	}
	require.NotEmpty(t, keys, "the DNS plan of %s has no DKIM record", stack.domain)
	return keys
}

// lookupTXTFrom answers DKIM key queries from records and nothing else, so a
// verification never depends on the internet.
func lookupTXTFrom(records map[string]string) func(string) ([]string, error) {
	return func(name string) ([]string, error) {
		value, ok := records[strings.ToLower(strings.TrimSuffix(name, "."))]
		if !ok {
			return nil, errors.New("no TXT record published for " + name)
		}
		return []string{value}, nil
	}
}

// verifyDKIM verifies every DKIM signature of raw against records. Mailpit
// returns the message as it received it; line endings are normalized to CRLF
// first, which is the form that was signed.
func verifyDKIM(t *testing.T, raw []byte, records map[string]string) []*dkim.Verification {
	t.Helper()
	crlf := bytes.ReplaceAll(bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n")), []byte("\n"), []byte("\r\n"))
	verifications, err := dkim.VerifyWithOptions(bytes.NewReader(crlf), &dkim.VerifyOptions{LookupTXT: lookupTXTFrom(records)})
	require.NoError(t, err)
	return verifications
}

// signaturesOf returns the verifications whose signing domain is domain
// (the DMARC-aligned ones for a From address at domain).
func signaturesOf(verifications []*dkim.Verification, domain string) []*dkim.Verification {
	var aligned []*dkim.Verification
	for _, verification := range verifications {
		if strings.EqualFold(verification.Domain, domain) {
			aligned = append(aligned, verification)
		}
	}
	return aligned
}

// sendByREST sends one transactional message through the REST API.
func sendByREST(t *testing.T, stack env, from, to, subject string) {
	t.Helper()
	sendTransactional(t, stack, from, to, subject)
}

// sendBySMTP sends one message through an authenticated submission session.
func sendBySMTP(t *testing.T, stack env, from, to, subject string) {
	t.Helper()
	client := dialSubmission(t, stack, "dkim")
	require.NoError(t, client.Mail(from))
	require.NoError(t, client.Rcpt(to))
	writer, err := client.Data()
	require.NoError(t, err)
	_, err = writer.Write([]byte(plainMessage(stack, from, to, subject, "e2e-dkim-"+stack.run, "dkim proof body")))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	require.NoError(t, client.Quit())
}

// TestDKIMSignatureVerifies proves, for a send through the REST API and one
// through SMTP submission, that the message in Mailpit carries a DKIM
// signature of the sending domain that verifies against the key the core
// publishes (the DKIM half of DMARC alignment), and that the same check
// rejects the message once its body is altered, so it cannot pass vacuously.
//
//nolint:paralleltest,tparallel // ordered steps against one shared stack
func TestDKIMSignatureVerifies(t *testing.T) {
	stack := load(t)
	published := publishedDKIMKeys(t, stack)
	sends := []struct {
		entryPoint string
		send       func(t *testing.T, stack env, from, to, subject string)
	}{
		{"rest api", sendByREST},
		{"smtp submission", sendBySMTP},
	}
	for _, tt := range sends {
		t.Run(tt.entryPoint, func(t *testing.T) {
			subject := "e2e dkim " + strings.ReplaceAll(tt.entryPoint, " ", "-") + " " + stack.run
			tt.send(t, stack, "dkim@"+stack.domain, "dkim@example.org", subject)
			raw := rawMailpitMessage(t, stack, waitForMailpitMessage(t, stack, subject))

			aligned := signaturesOf(verifyDKIM(t, raw, published), stack.domain)
			require.NotEmpty(t, aligned, "no DKIM signature with d=%s", stack.domain)
			for _, verification := range aligned {
				require.NoError(t, verification.Err, "signature d=%s does not verify", verification.Domain)
			}

			tampered := append(bytes.Clone(raw), []byte("tampered after signing\r\n")...)
			for _, verification := range signaturesOf(verifyDKIM(t, tampered, published), stack.domain) {
				assert.Error(t, verification.Err, "an altered body must fail DKIM verification")
			}
		})
	}
}
