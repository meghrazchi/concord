package domain

import (
	"context"
	"errors"
	"fmt"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Mail-client ports (docs/INBOX.md "Connecting a mail client"). Plain-text
// ports (143, 110) are not open.
const (
	imapTLSPort            = 993
	pop3TLSPort            = 995
	submissionTLSPort      = 465
	submissionStartTLSPort = 587
	autodiscoverPort       = 443
)

// MailClientProtocol is a protocol a mail client connects with.
type MailClientProtocol string

// Mail-client protocols.
const (
	MailProtocolIMAP MailClientProtocol = "imap"
	MailProtocolPOP3 MailClientProtocol = "pop3"
	MailProtocolSMTP MailClientProtocol = "smtp"
)

// MailClientSecurity is how a mail client secures its connection.
type MailClientSecurity string

// Mail-client connection security.
const (
	MailSecurityTLS      MailClientSecurity = "tls"
	MailSecurityStartTLS MailClientSecurity = "starttls"
)

// MailClientServer is one server a mail client may use.
type MailClientServer struct {
	// Protocol is the protocol served.
	Protocol MailClientProtocol
	// Host is the server's host name.
	Host string
	// Port is the TCP port.
	Port uint16
	// Security is how the connection is secured.
	Security MailClientSecurity
}

// MailClientServers returns the servers every inbox domain offers: IMAP
// and POP3 over TLS, and SMTP submission over TLS and over STARTTLS, in
// the order a client should prefer them.
func (c Config) MailClientServers() []MailClientServer {
	return []MailClientServer{
		{MailProtocolIMAP, c.IMAPHost, imapTLSPort, MailSecurityTLS},
		{MailProtocolPOP3, c.POP3Host, pop3TLSPort, MailSecurityTLS},
		{MailProtocolSMTP, c.SubmissionHost, submissionTLSPort, MailSecurityTLS},
		{MailProtocolSMTP, c.SubmissionHost, submissionStartTLSPort, MailSecurityStartTLS},
	}
}

// srvDiscovery is one SRV record of mail-client discovery (RFC 6186, with
// implicit TLS per RFC 8314).
type srvDiscovery struct {
	// label is the owner name below the domain, "_service._tcp".
	label string
	// port is the service port.
	port uint16
	// host picks the host of the service from the configuration; an empty
	// host leaves the record out.
	host func(Config) string
	// notOffered makes the record a null-target SRV (RFC 6186 section 4):
	// the service has a host but is not offered in plain text.
	notOffered bool
}

// srvDiscoveries are the SRV records of an inbox domain, in plan order:
// the TLS services, then the plain-text services that are not offered.
var srvDiscoveries = []srvDiscovery{
	{label: "_imaps._tcp", port: imapTLSPort, host: func(c Config) string { return c.IMAPHost }},
	{label: "_pop3s._tcp", port: pop3TLSPort, host: func(c Config) string { return c.POP3Host }},
	{label: "_submissions._tcp", port: submissionTLSPort, host: func(c Config) string { return c.SubmissionHost }},
	{label: "_submission._tcp", port: submissionStartTLSPort, host: func(c Config) string { return c.SubmissionHost }},
	{label: "_imap._tcp", host: func(c Config) string { return c.IMAPHost }, notOffered: true},
	{label: "_pop3._tcp", host: func(c Config) string { return c.POP3Host }, notOffered: true},
	{label: "_autodiscover._tcp", port: autodiscoverPort, host: func(c Config) string { return c.AutoconfigHost }},
}

// srvPriority and srvWeight are the priority and weight of every discovery
// record: Concord offers one server per service.
const (
	srvPriority = 0
	srvWeight   = 1
)

// clientConfigRecords are the autoconfig and autodiscover CNAMEs and the
// SRV discovery records of an inbox domain. They are optional: mail
// clients fall back to asking the user for the settings. A service whose
// host is not configured (empty) gets no SRV record.
//
// _imap._tcp and _pop3._tcp (when their TLS twin has a host) point at "." with weight and port 0: the
// platform serves IMAP and POP3 only over TLS, and a null target tells a
// client that looks for the plain-text service that there is none
// (RFC 6186 section 4), so it does not fall back to port 143 or 110.
func (c Config) clientConfigRecords(domain model.Domain) []model.DNSRecord {
	out := make([]model.DNSRecord, 0, 2+len(srvDiscoveries))
	for _, label := range []string{autoconfigLabel, autodiscoverLabel} {
		out = append(out, model.DNSRecord{
			Purpose: model.DNSClientConfig, Type: model.DNSTypeCNAME,
			Name: label + "." + domain.Name, Value: c.AutoconfigHost, TTL: c.TTL,
		})
	}
	for _, discovery := range srvDiscoveries {
		host := discovery.host(c)
		if host == "" {
			continue
		}
		value := model.FormatSRVValue(srvWeight, discovery.port, host)
		if discovery.notOffered {
			value = model.FormatSRVValue(0, 0, model.SRVNullTarget)
		}
		out = append(out, model.DNSRecord{
			Purpose: model.DNSClientConfig, Type: model.DNSTypeSRV,
			Name: discovery.label + "." + domain.Name, Value: value, Priority: srvPriority, TTL: c.TTL,
		})
	}
	return out
}

// inboxEnabled reports whether domain receives mail through Concord.
func (s *Service) inboxEnabled(ctx context.Context, domain model.Domain) (bool, error) {
	if s.inbox == nil {
		return false, nil
	}
	settings, err := s.inbox.GetInboundSettings(ctx, domain.OrgID, domain.ID)
	switch {
	case errors.Is(err, model.ErrNotFound):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("domain: inbound settings: %w", err)
	}
	return settings.Enabled, nil
}

// planFor returns the DNS plan of domain: the base plan, and the
// mail-client records when the domain receives mail.
func (s *Service) planFor(ctx context.Context, domain model.Domain, keys []model.DKIMKey) ([]model.DNSRecord, error) {
	plan := s.cfg.Plan(domain, keys, s.clock.Now())
	enabled, err := s.inboxEnabled(ctx, domain)
	if err != nil {
		return nil, err
	}
	if enabled {
		plan = append(plan, s.cfg.clientConfigRecords(domain)...)
	}
	if s.cfg.TrackingEnabled() {
		plan = append(plan, s.cfg.trackingRecord(domain))
	}
	bimi, _, err := s.bimiPlan(ctx, domain)
	if err != nil {
		return nil, err
	}
	if bimi != nil {
		plan = append(plan, *bimi)
	}
	return plan, nil
}

// MailClientServersFor returns the servers mail clients use for the
// domain name, for the edge's autoconfig and autodiscover hosts. It is a
// platform lookup through ports.DomainStore.LookupDomainByName. Errors:
// model.ErrNotFound for a malformed name, an unknown domain, one that is
// not verified or is paused or suspended, and one without inbound mail
// (all the same, so the answer says nothing about which domains exist);
// model.ErrUnavailable (wrapped) when a store is down.
func (s *Service) MailClientServersFor(ctx context.Context, name string) ([]MailClientServer, error) {
	notFound := fmt.Errorf("domain: mail client config: %w", model.ErrNotFound)
	normalized, err := NormalizeName(name)
	if err != nil || normalized != name {
		return nil, notFound
	}
	d, err := s.domains.LookupDomainByName(ctx, normalized)
	switch {
	case errors.Is(err, model.ErrNotFound):
		return nil, notFound
	case err != nil:
		return nil, fmt.Errorf("domain: mail client config lookup: %w", err)
	}
	if !policyServable(d) {
		return nil, notFound
	}
	enabled, err := s.inboxEnabled(ctx, d)
	if err != nil {
		return nil, err
	}
	if !enabled {
		return nil, notFound
	}
	return s.cfg.MailClientServers(), nil
}
