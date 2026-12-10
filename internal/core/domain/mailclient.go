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

// clientConfigRecords are the autoconfig and autodiscover CNAMEs of an
// inbox domain. They are optional: mail clients fall back to asking the
// user for the settings.
func (c Config) clientConfigRecords(domain model.Domain) []model.DNSRecord {
	out := make([]model.DNSRecord, 0, 2)
	for _, label := range []string{autoconfigLabel, autodiscoverLabel} {
		out = append(out, model.DNSRecord{
			Purpose: model.DNSClientConfig, Type: model.DNSTypeCNAME,
			Name: label + "." + domain.Name, Value: c.AutoconfigHost, TTL: c.TTL,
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
