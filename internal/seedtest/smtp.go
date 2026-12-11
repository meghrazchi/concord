package seedtest

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"strings"
	"time"
)

// ImplicitTLSPort is SMTP submission over implicit TLS (RFC 8314); the
// other submission port, 587, requires STARTTLS.
const ImplicitTLSPort = "465"

// SMTPSender submits test messages to the platform's SMTP submission
// service (docs/SMTP.md), signing in with the credential of the message's
// pool: the sending organization decides the egress pool.
type SMTPSender struct {
	// Address is host:port of the submission service: 465 (implicit TLS)
	// or 587 (STARTTLS, required).
	Address string
	// Credentials maps a pool name to the credential that sends as it.
	Credentials map[string]SubmissionCredential
	// ImplicitTLS speaks TLS from the first byte (port 465); otherwise the
	// connection must upgrade with STARTTLS. There is no plaintext mode.
	ImplicitTLS bool
	// TLSConfig overrides the default (TLS 1.2 or later, system roots).
	TLSConfig *tls.Config
	// Now stamps the Date header (nil: time.Now).
	Now func() time.Time
}

var _ Sender = (*SMTPSender)(nil)

// Send submits message. Errors never contain the password.
func (s *SMTPSender) Send(ctx context.Context, message Outgoing) error {
	credential, ok := s.Credentials[message.Pool.Name]
	if !ok {
		return fmt.Errorf("no submission credential for pool %s", message.Pool.Name)
	}
	host, port, err := net.SplitHostPort(s.Address)
	if err != nil {
		return errors.New("the submission address is not host:port")
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
	if s.TLSConfig != nil {
		tlsConfig = s.TLSConfig.Clone()
		if tlsConfig.ServerName == "" {
			tlsConfig.ServerName = host
		}
	}
	client, err := s.connect(ctx, host, port, tlsConfig)
	if err != nil {
		return err
	}
	defer func() { ignore(client.Close()) }() // after QUIT a close error changes nothing
	if err := client.Auth(smtp.PlainAuth("", credential.Username, credential.Password, host)); err != nil {
		return fmt.Errorf("submission sign-in failed: %w", err)
	}
	if err := client.Mail(message.From); err != nil {
		return fmt.Errorf("submission refused the sender: %w", err)
	}
	for _, recipient := range message.To {
		if err := client.Rcpt(recipient); err != nil {
			return fmt.Errorf("submission refused a seed recipient: %w", err)
		}
	}
	body, err := client.Data()
	if err != nil {
		return fmt.Errorf("submission refused DATA: %w", err)
	}
	if _, err := body.Write(s.compose(message)); err != nil {
		return fmt.Errorf("write the message: %w", err)
	}
	if err := body.Close(); err != nil {
		return fmt.Errorf("submission refused the message: %w", err)
	}
	if err := client.Quit(); err != nil {
		return fmt.Errorf("submission QUIT: %w", err)
	}
	return nil
}

// connect opens the connection with TLS: implicit on 465, STARTTLS otherwise.
func (s *SMTPSender) connect(ctx context.Context, host, port string, tlsConfig *tls.Config) (*smtp.Client, error) {
	dialer := net.Dialer{Timeout: defaultDialTimeout}
	raw, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return nil, fmt.Errorf("connect to the submission service: %w", err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		ignore(raw.SetDeadline(deadline)) // a connection that cannot take a deadline is still bounded by the dial timeout and the context
	}
	conn := raw
	if s.ImplicitTLS {
		conn = tls.Client(raw, tlsConfig)
	}
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		ignore(raw.Close()) // the greeting error is the one to report
		return nil, fmt.Errorf("submission greeting: %w", err)
	}
	if !s.ImplicitTLS {
		if err := client.StartTLS(tlsConfig); err != nil {
			ignore(client.Close()) // the STARTTLS error is the one to report
			return nil, fmt.Errorf("submission STARTTLS: %w", err)
		}
	}
	return client, nil
}

// compose builds the RFC 5322 message with CRLF line ends (concord-smtp
// refuses a bare LF). Pool and tag are validated names, so no header can be
// injected through them.
func (s *SMTPSender) compose(message Outgoing) []byte {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	_, fromDomain, _ := strings.Cut(message.From, "@")
	lines := []string{
		"From: Concord seed test <" + message.From + ">",
		"To: " + strings.Join(message.To, ", "),
		"Subject: Concord seed test " + message.Tag,
		"Date: " + now().UTC().Format(time.RFC1123Z),
		"Message-ID: <" + message.Tag + "@" + fromDomain + ">",
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=utf-8",
		"X-Concord-Idempotency-Key: " + message.Tag,
	}
	if message.Stream == StreamMarketing {
		lines = append(lines, "X-Concord-Stream: marketing")
	}
	lines = append(lines, "",
		"This is an automated placement test from Concord's deliverability monitoring.",
		"Test id: "+message.Tag,
		"No action is needed; the message is deleted after it is checked.",
		"")
	return []byte(strings.Join(lines, "\r\n"))
}
