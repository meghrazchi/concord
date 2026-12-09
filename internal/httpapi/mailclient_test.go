package httpapi_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	autoconfigHost      = "autoconfig.acme.test"
	autodiscoverHost    = "autodiscover.acme.test"
	thunderbirdPath     = "/mail/config-v1.1.xml?emailaddress=ana@acme.test"
	autodiscoverPOXPath = "/autodiscover/autodiscover.xml"
)

func pox(address string) *strings.Reader {
	return strings.NewReader(`<?xml version="1.0" encoding="utf-8"?>
<Autodiscover xmlns="http://schemas.microsoft.com/exchange/autodiscover/outlook/requestschema/2006">
  <Request><EMailAddress>` + address + `</EMailAddress>
  <AcceptableResponseSchema>http://schemas.microsoft.com/exchange/autodiscover/outlook/responseschema/2006a</AcceptableResponseSchema></Request>
</Autodiscover>`)
}

func TestEdgeThunderbirdAutoconfigListsServers(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	for _, path := range []string{thunderbirdPath, "/.well-known/autoconfig/mail/config-v1.1.xml?emailaddress=ana@acme.test"} {
		recorder := env.do(t, http.MethodGet, autoconfigHost, path, "", nil)
		require.Equal(t, http.StatusOK, recorder.Code, path)
		assert.Equal(t, "application/xml; charset=utf-8", recorder.Header().Get("Content-Type"))
		body := recorder.Body.String()
		assert.Contains(t, body, `<incomingServer type="imap">`)
		assert.Contains(t, body, "<hostname>imap.concord.example</hostname>\n      <port>993</port>\n      <socketType>SSL</socketType>")
		assert.Contains(t, body, `<incomingServer type="pop3">`)
		assert.Contains(t, body, "<port>995</port>")
		assert.Contains(t, body, "<port>465</port>")
		assert.Contains(t, body, "<socketType>STARTTLS</socketType>")
		assert.Contains(t, body, "<username>%EMAILADDRESS%</username>")
		assert.NotContains(t, body, "ana@", "the answer is per domain, never per address")
	}
	assert.Equal(t, http.StatusOK, env.do(t, http.MethodGet, autoconfigHost, "/mail/config-v1.1.xml", "", nil).Code, "emailaddress is optional")
}

func TestEdgeThunderbirdAutoconfigRefusesUnknownDomainAndForeignAddress(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	unknown := env.do(t, http.MethodGet, "autoconfig.unknown.test", "/mail/config-v1.1.xml?emailaddress=ana@unknown.test", "", nil)
	assert.Equal(t, http.StatusNotFound, unknown.Code)
	foreign := env.do(t, http.MethodGet, autoconfigHost, "/mail/config-v1.1.xml?emailaddress=ana@other.test", "", nil)
	assert.Equal(t, http.StatusNotFound, foreign.Code)
	assert.Equal(t, unknown.Body.String(), foreign.Body.String(), "one 404 body")
}

func TestEdgeOutlookAutodiscoverListsServers(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	recorder := env.do(t, http.MethodPost, autodiscoverHost, autodiscoverPOXPath, "text/xml", pox("ana@acme.test"))
	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "text/xml; charset=utf-8", recorder.Header().Get("Content-Type"))
	body := recorder.Body.String()
	assert.Contains(t, body, "<Type>IMAP</Type>")
	assert.Contains(t, body, "<Server>imap.concord.example</Server>")
	assert.Contains(t, body, "<Port>993</Port>")
	assert.Contains(t, body, "<Type>POP3</Type>")
	assert.Contains(t, body, "<Type>SMTP</Type>")
	assert.Contains(t, body, "<Port>587</Port>")
	assert.Contains(t, body, "<Encryption>TLS</Encryption>")
	assert.Contains(t, body, "<LoginName>ana@acme.test</LoginName>")

	capitalized := env.do(t, http.MethodPost, autodiscoverHost, "/Autodiscover/Autodiscover.xml", "text/xml", pox("ana@acme.test"))
	assert.Equal(t, http.StatusOK, capitalized.Code, "Outlook spells the path with capitals")
}

func TestEdgeOutlookAutodiscoverEscapesTheAddress(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	recorder := env.do(t, http.MethodPost, autodiscoverHost, autodiscoverPOXPath, "text/xml", pox("a&lt;b@acme.test"))
	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Contains(t, recorder.Body.String(), "<LoginName>a&lt;b@acme.test</LoginName>")
}

func TestEdgeOutlookAutodiscoverRejectsBadBodies(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	oversized := strings.NewReader("<Autodiscover><Request><EMailAddress>" + strings.Repeat("a", 8<<10) + "@acme.test</EMailAddress></Request></Autodiscover>")
	for name, body := range map[string]*strings.Reader{
		"oversized":       oversized,
		"not xml":         strings.NewReader("ana@acme.test"),
		"wrong root":      strings.NewReader("<Other><Request><EMailAddress>ana@acme.test</EMailAddress></Request></Other>"),
		"no address":      strings.NewReader("<Autodiscover><Request></Request></Autodiscover>"),
		"truncated":       strings.NewReader("<Autodiscover><Request><EMailAddress>ana@acme.test"),
		"external entity": strings.NewReader(`<!DOCTYPE a [<!ENTITY x SYSTEM "file:///etc/passwd">]><Autodiscover><Request><EMailAddress>&x;</EMailAddress></Request></Autodiscover>`),
	} {
		recorder := env.do(t, http.MethodPost, autodiscoverHost, autodiscoverPOXPath, "text/xml", body)
		assert.Equal(t, http.StatusBadRequest, recorder.Code, name)
		assert.NotContains(t, recorder.Body.String(), "root:", name)
	}
}

func TestEdgeOutlookAutodiscoverRefusesUnknownDomainAndForeignAddress(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	unknown := env.do(t, http.MethodPost, "autodiscover.unknown.test", autodiscoverPOXPath, "text/xml", pox("ana@unknown.test"))
	assert.Equal(t, http.StatusNotFound, unknown.Code)
	foreign := env.do(t, http.MethodPost, autodiscoverHost, autodiscoverPOXPath, "text/xml", pox("ana@other.test"))
	assert.Equal(t, http.StatusNotFound, foreign.Code)
}

func TestEdgeAutodiscoverJSONRedirectsToTheXMLEndpoint(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	recorder := env.do(t, http.MethodGet, autodiscoverHost, "/autodiscover/autodiscover.json/v1.0/ana@acme.test?Protocol=AutodiscoverV1", "", nil)
	require.Equal(t, http.StatusOK, recorder.Code)
	assert.JSONEq(t, `{"Protocol":"AutodiscoverV1","Url":"https://autodiscover.acme.test/autodiscover/autodiscover.xml"}`, recorder.Body.String())

	other := env.do(t, http.MethodGet, autodiscoverHost, "/autodiscover/autodiscover.json/v1.0/ana@acme.test?Protocol=ActiveSync", "", nil)
	assert.Equal(t, http.StatusBadRequest, other.Code)
	assert.Contains(t, other.Body.String(), "InvalidProtocol")

	unknown := env.do(t, http.MethodGet, "autodiscover.unknown.test", "/autodiscover/autodiscover.json/v1.0/ana@unknown.test?Protocol=AutodiscoverV1", "", nil)
	assert.Equal(t, http.StatusNotFound, unknown.Code)
}

func TestEdgeMailClientCoreUnavailable(t *testing.T) {
	t.Parallel()
	env := newEdgeEnv(t, nil)
	env.core.err = assert.AnError
	recorder := env.do(t, http.MethodGet, autoconfigHost, thunderbirdPath, "", nil)
	assert.Equal(t, http.StatusServiceUnavailable, recorder.Code, "a core failure is never a 404")
}
