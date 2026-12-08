package telemetry

import "strings"

// Metric attributes become Prometheus labels: every value is a new series
// kept for 30 days, readable by everyone with dashboard access. A metric
// attribute therefore never carries personal data, a secret, a tenant
// identifier (organization, domain or message IDs belong in traces and
// exemplars, observability skill §3) or an unbounded value such as a raw
// URL path, a client address or a Host header. DeniedAttribute decides it
// from the key, the View drops denied attributes at run time (so a library
// cannot leak them either), and TestInstrumentsFollowTheMetricRules fails
// when Concord code records one.

// Reasons returned by DeniedAttribute.
const (
	ReasonPersonalData = "personal data (addresses, subjects, bodies, names of people)"
	ReasonSecret       = "secret or credential"
	ReasonTenant       = "tenant or object identifier: unbounded and tenant-identifying (use traces or exemplars)"
	ReasonRawRequest   = "raw request data: unbounded (use the route template, http.route)"
	ReasonNetworkPeer  = "network address or port: unbounded and possibly personal data"
)

// deniedKeys are attribute keys refused as a whole.
var deniedKeys = map[string]string{
	"url.full":            ReasonRawRequest,
	"url.original":        ReasonRawRequest,
	"http.url":            ReasonRawRequest,
	"user_agent.original": ReasonRawRequest,
	"http.user_agent":     ReasonRawRequest,
}

// deniedParts refuses every key with one of these words as a part (parts
// are separated by '.', '_' or '-'; case is ignored), so "concord.org_id",
// "recipient_domain" and "url.path" are all caught.
var deniedParts = map[string]string{
	"email": ReasonPersonalData, "mail": ReasonPersonalData, "recipient": ReasonPersonalData,
	"rcpt": ReasonPersonalData, "sender": ReasonPersonalData, "subject": ReasonPersonalData,
	"body": ReasonPersonalData, "phone": ReasonPersonalData, "username": ReasonPersonalData,

	"token": ReasonSecret, "secret": ReasonSecret, "password": ReasonSecret, "passwd": ReasonSecret,
	"authorization": ReasonSecret, "cookie": ReasonSecret, "key": ReasonSecret, "apikey": ReasonSecret,
	"credential": ReasonSecret, "dkim": ReasonSecret,

	"org": ReasonTenant, "organization": ReasonTenant, "tenant": ReasonTenant, "user": ReasonTenant,
	"account": ReasonTenant, "customer": ReasonTenant, "id": ReasonTenant, "uuid": ReasonTenant,
	"domain": ReasonTenant, "host": ReasonTenant, "hostname": ReasonTenant,

	"path": ReasonRawRequest, "query": ReasonRawRequest, "uri": ReasonRawRequest,
	"target": ReasonRawRequest, "fragment": ReasonRawRequest, "agent": ReasonRawRequest,

	"ip": ReasonNetworkPeer, "address": ReasonNetworkPeer, "addr": ReasonNetworkPeer,
	"peer": ReasonNetworkPeer, "port": ReasonNetworkPeer, "sock": ReasonNetworkPeer,
}

// allowedAttributes are the reviewed exceptions: a key the deny list
// refuses that one instrument may carry, with why its values are bounded
// and not personal. Keep this list short; prefer a bounded label instead.
var allowedAttributes = map[string]map[string]string{
	// The platform's own egress IPs: a fixed inventory of a few dozen
	// addresses owned by Concord, not by people (concord_ip_dnsbl_listed
	// alerts per IP so on-call knows which one to drain).
	"ip": {"concord_ip_dnsbl_listed": "platform egress inventory"},
}

// DeniedAttribute reports whether key may not be an attribute of the
// metric instrument named instrument, and why.
func DeniedAttribute(instrument, key string) (reason string, denied bool) {
	if exceptions, ok := allowedAttributes[key]; ok {
		if _, ok := exceptions[instrument]; ok {
			return "", false
		}
	}
	if r, ok := deniedKeys[strings.ToLower(key)]; ok {
		return r, true
	}
	for part := range strings.FieldsFuncSeq(key, isKeySeparator) {
		if r, ok := deniedParts[strings.ToLower(part)]; ok {
			return r, true
		}
	}
	return "", false
}

func isKeySeparator(r rune) bool { return r == '.' || r == '_' || r == '-' }
