package domain

import (
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Config holds the platform values the DNS plan points customers at
// (docs/DNS.md §2).
type Config struct {
	// SPFInclude is the platform SPF record customers include
	// (CONCORD_DNS_SPF_INCLUDE).
	SPFInclude string
	// ReturnPathHost is the target of the bounce.<domain> CNAME
	// (CONCORD_DNS_RETURN_PATH_HOST).
	ReturnPathHost string
	// DMARCRUA is the aggregate-report address of the suggested DMARC record
	// (CONCORD_DNS_DMARC_RUA).
	DMARCRUA string
	// MXHosts are the inbound MX hosts in preference order (optional records).
	MXHosts []string
	// MTASTSHost is the target of the mta-sts.<domain> CNAME (optional).
	MTASTSHost string
	// TLSRPTRUA is the TLS-RPT report address (optional).
	TLSRPTRUA string
	// AutoconfigHost is the target of the autoconfig.<domain> and
	// autodiscover.<domain> CNAMEs of inbox domains
	// (CONCORD_DNS_AUTOCONFIG_HOST).
	AutoconfigHost string
	// IMAPHost, POP3Host and SubmissionHost are the servers mail clients
	// are told to use (CONCORD_DNS_IMAP_HOST, CONCORD_DNS_POP3_HOST,
	// CONCORD_DNS_SMTP_HOST).
	IMAPHost, POP3Host, SubmissionHost string
	// TrackingHost is the target of the optional links.<domain> CNAME that
	// serves click and open tracking (CONCORD_DNS_TRACKING_HOST). Empty
	// means the platform offers no tracking: the plan has no such record and
	// a domain cannot turn tracking on.
	TrackingHost string
	// TTL is the suggested TTL of every record in seconds.
	TTL uint32
	// ReportAddresses, when set, gives every domain its own report
	// addresses: the mailbox of DMARCRUA and TLSRPTRUA gains a per-domain
	// token (dmarc+<token>@host), which maps the reports to the domain
	// (feedback.Tokens, CONCORD_REPORT_TOKEN_SECRETS). Nil keeps the shared
	// addresses.
	ReportAddresses ReportAddresser
	// DelegatedZone is the platform's _dk zone, for example
	// "_dk.concord.example" (CONCORD_DNS_DKIM_ZONE). Empty turns CNAME
	// delegation of DKIM off: every domain publishes its keys directly.
	DelegatedZone string
	// MTASTSEnforceAfter is how long after verification the MTA-STS
	// policy stays in mode testing (CONCORD_MTA_STS_ENFORCE_AFTER); zero
	// means DefaultMTASTSEnforceAfter.
	MTASTSEnforceAfter time.Duration
	// OwnershipZone is the platform zone below which the CNAME form of the
	// ownership record points: _concord.<domain> CNAME <token>.<zone>
	// (CONCORD_DNS_OWNERSHIP_ZONE, for example "verify.concord.example").
	OwnershipZone string
	// OwnershipLossAfter is how long the ownership record of an active or
	// degraded domain may stay missing before the domain is paused
	// (CONCORD_DNS_OWNERSHIP_LOSS_AFTER); zero means
	// DefaultOwnershipLossAfter.
	OwnershipLossAfter time.Duration
}

// DefaultOwnershipLossAfter is the default Config.OwnershipLossAfter
// (docs/DNS.md, "Domain claiming").
const DefaultOwnershipLossAfter = 72 * time.Hour

// ReportAddresser derives a domain's report address from a mailbox
// (implemented by *feedback.Tokens).
type ReportAddresser interface {
	// Address returns mailbox with the domain's token added to its local
	// part.
	Address(mailbox string, id model.DomainID) string
}

// reportURI returns the rua URI of uri ("mailto:<mailbox>") for d.
func (c Config) reportURI(uri string, d model.Domain) string {
	mailbox, ok := strings.CutPrefix(uri, "mailto:")
	if c.ReportAddresses == nil || !ok {
		return uri
	}
	return "mailto:" + c.ReportAddresses.Address(mailbox, d.ID)
}

// DefaultConfig returns the documented defaults.
func DefaultConfig() Config {
	return Config{
		SPFInclude:     "spf.concord.example",
		ReturnPathHost: "bounce.concord.example",
		DMARCRUA:       "mailto:dmarc@concord.example",
		MXHosts:        []string{"mx1.concord.example", "mx2.concord.example"},
		MTASTSHost:     "mta-sts.concord.example",
		TLSRPTRUA:      "mailto:tlsrpt@concord.example",
		AutoconfigHost: "autoconfig.concord.example",
		OwnershipZone:  "verify.concord.example",
		IMAPHost:       "imap.concord.example",
		POP3Host:       "pop.concord.example",
		SubmissionHost: "smtp.concord.example",
		TTL:            3600,
	}
}

// Effective returns c with the documented defaults filled in, as the
// service uses it.
func (c Config) Effective() Config { return c.withDefaults() }

// withDefaults fills empty fields from DefaultConfig.
func (c Config) withDefaults() Config {
	defaults := DefaultConfig()
	if c.SPFInclude == "" {
		c.SPFInclude = defaults.SPFInclude
	}
	if c.ReturnPathHost == "" {
		c.ReturnPathHost = defaults.ReturnPathHost
	}
	if c.DMARCRUA == "" {
		c.DMARCRUA = defaults.DMARCRUA
	}
	if len(c.MXHosts) == 0 {
		c.MXHosts = defaults.MXHosts
	}
	if c.MTASTSHost == "" {
		c.MTASTSHost = defaults.MTASTSHost
	}
	if c.TLSRPTRUA == "" {
		c.TLSRPTRUA = defaults.TLSRPTRUA
	}
	if c.TTL == 0 {
		c.TTL = defaults.TTL
	}
	c.OwnershipZone = hostOrDefault(c.OwnershipZone, defaults.OwnershipZone)
	if c.OwnershipLossAfter == 0 {
		c.OwnershipLossAfter = DefaultOwnershipLossAfter
	}
	c.AutoconfigHost = hostOrDefault(c.AutoconfigHost, defaults.AutoconfigHost)
	c.IMAPHost = hostOrDefault(c.IMAPHost, defaults.IMAPHost)
	c.POP3Host = hostOrDefault(c.POP3Host, defaults.POP3Host)
	c.SubmissionHost = hostOrDefault(c.SubmissionHost, defaults.SubmissionHost)
	c.SPFInclude = strings.ToLower(strings.TrimSuffix(c.SPFInclude, "."))
	c.ReturnPathHost = strings.ToLower(strings.TrimSuffix(c.ReturnPathHost, "."))
	c.MTASTSHost = strings.ToLower(strings.TrimSuffix(c.MTASTSHost, "."))
	c.TrackingHost = strings.ToLower(strings.TrimSuffix(c.TrackingHost, "."))
	c.DelegatedZone = strings.ToLower(strings.TrimSuffix(c.DelegatedZone, "."))
	return c
}

// hostOrDefault returns host in lower case without a trailing dot, or
// fallback when host is empty.
func hostOrDefault(host, fallback string) string {
	if host == "" {
		host = fallback
	}
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

// Record names below a customer domain.
const (
	ownershipLabel    = "_concord"
	returnPathLabel   = "bounce"
	dmarcLabel        = "_dmarc"
	mtaSTSLabel       = "mta-sts"
	mtaSTSTXTLabel    = "_mta-sts"
	tlsRPTLabel       = "_smtp._tls"
	dkimLabel         = "_domainkey"
	autoconfigLabel   = "autoconfig"
	autodiscoverLabel = "autodiscover"
	verifyPrefix      = "concord-verify="
)

// Plan returns the records a customer publishes for domain at now, in a stable
// order: ownership, SPF, DKIM (one per key that is not erased, in key
// order; a delegated domain lists CNAMEs into the platform's _dk zone, and
// the optional CNAMEs of the selectors its next rotation uses), return-path,
// DMARC, then the optional inbound records (MX, MTA-STS, TLS-RPT). Only active DKIM keys are required: a pending key is
// published before it signs (rotation switches to it once its records
// verify) and a retired key stays published for in-flight mail until the
// rotator erases it; neither decides the domain's status. The _mta-sts TXT
// id is the id of the policy the edge serves at now (MTASTSPolicy), so it
// changes when the policy does (the switch from testing to enforce).
func (c Config) Plan(domain model.Domain, keys []model.DKIMKey, now time.Time) []model.DNSRecord {
	rec := func(purpose model.DNSRecordPurpose, typ model.DNSRecordType, name, value string, required bool) model.DNSRecord {
		return model.DNSRecord{Purpose: purpose, Type: typ, Name: name, Value: value, TTL: c.TTL, Required: required}
	}
	out := make([]model.DNSRecord, 0, 8+len(keys)+len(c.MXHosts))
	out = append(out,
		c.OwnershipRecord(domain.Name, domain.VerifyToken),
		rec(model.DNSSPF, model.DNSTypeTXT, domain.Name, "v=spf1 include:"+c.SPFInclude+" ~all", true),
	)
	for i := range keys {
		if k := &keys[i]; !k.Erased() {
			out = append(out, c.dkimRecord(domain, k))
		}
	}
	if c.delegates(domain) {
		out = append(out, c.standbyRecords(domain, keys)...)
	}
	out = append(out,
		rec(model.DNSReturnPath, model.DNSTypeCNAME, returnPathLabel+"."+domain.Name, c.ReturnPathHost, true),
		rec(model.DNSDMARC, model.DNSTypeTXT, dmarcLabel+"."+domain.Name, "v=DMARC1; p=none; rua="+c.reportURI(c.DMARCRUA, domain), true),
	)
	for i, host := range c.MXHosts {
		mx := rec(model.DNSMX, model.DNSTypeMX, domain.Name, strings.ToLower(strings.TrimSuffix(host, ".")), false)
		mx.Priority = uint16(10 * (i + 1))
		out = append(out, mx)
	}
	out = append(out,
		rec(model.DNSMTASTS, model.DNSTypeTXT, mtaSTSTXTLabel+"."+domain.Name, mtastsTXT(c.MTASTSPolicy(domain, now).ID), false),
		rec(model.DNSMTASTS, model.DNSTypeCNAME, mtaSTSLabel+"."+domain.Name, c.MTASTSHost, false),
		rec(model.DNSTLSRPT, model.DNSTypeTXT, tlsRPTLabel+"."+domain.Name, "v=TLSRPTv1; rua="+c.reportURI(c.TLSRPTRUA, domain), false),
	)
	return out
}

// OwnershipRecord is the TXT record that proves a customer controls the
// DNS of name: _concord.<name> TXT concord-verify=<token>. The CNAME form
// _concord.<name> CNAME <token>.<OwnershipZone> is accepted in its place
// (the checker tries both) and is not a second row of the plan.
func (c Config) OwnershipRecord(name, token string) model.DNSRecord {
	return model.DNSRecord{
		Purpose: model.DNSOwnership, Type: model.DNSTypeTXT, Name: ownershipLabel + "." + name,
		Value: verifyPrefix + token, TTL: c.TTL, Required: true,
	}
}

// OwnershipCNAMETarget is the target of the CNAME form of the ownership
// record for token.
func (c Config) OwnershipCNAMETarget(token string) string {
	return strings.ToLower(token) + "." + c.OwnershipZone
}

// Withdrawn returns the DKIM records of d's erased keys: they left the plan,
// and an apply through a provider connection removes them from the zone
// (Service.Diff). A delegated domain has none: its keys are withdrawn from
// Concord's own _dk zone (KeyZone), and the customer's CNAMEs stay for the
// selector's next use.
func (c Config) Withdrawn(d model.Domain, keys []model.DKIMKey) []model.DNSRecord {
	if c.delegates(d) {
		return nil
	}
	var out []model.DNSRecord
	for i := range keys {
		if k := &keys[i]; k.Erased() {
			out = append(out, c.dkimRecord(d, k))
		}
	}
	return out
}

// dkimRecord is the record of key k in the customer's zone: the TXT record
// of a direct domain, the CNAME into the _dk zone of a delegated one. It is
// required only while k signs.
func (c Config) dkimRecord(d model.Domain, k *model.DKIMKey) model.DNSRecord {
	if c.delegates(d) {
		return c.delegatedRecord(d, k)
	}
	return model.DNSRecord{
		Purpose: model.DNSDKIM, Type: model.DNSTypeTXT, Name: k.Selector + "." + dkimLabel + "." + d.Name,
		Value: dkimValue(k.Algorithm, k.PublicKey), TTL: c.TTL, Required: k.Status == model.DKIMKeyActive,
	}
}

func dkimKeyType(alg model.DKIMAlgorithm) string {
	if alg == model.DKIMEd25519SHA256 {
		return "ed25519"
	}
	return "rsa"
}

func dkimValue(alg model.DKIMAlgorithm, pub []byte) string {
	return fmt.Sprintf("v=DKIM1; k=%s; p=%s", dkimKeyType(alg), base64.StdEncoding.EncodeToString(pub))
}
