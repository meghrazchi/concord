package smtpd

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"

	"connectrpc.com/connect"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

// The mailbox relay is the in-cluster listener (port 2525) that accepts the
// outbound mail of mailbox users from Stalwart (docs/SMTP.md §9).
//
// TLS from the first byte (implicit TLS), not STARTTLS, for three reasons:
// the client identity is verified before a single SMTP byte is exchanged, so
// an unauthenticated peer never reaches the command parser; there is no
// plaintext phase to strip or inject into (STARTTLS downgrade and command
// injection); and the port serves one known client, so no mail client needs
// the optional upgrade. There is no AUTH: the verified client certificate is
// the credential, and a connection without one is closed in the handshake.

// RelayOptions configures the mailbox relay listener. Server.Options.Relay
// nil leaves it disabled.
type RelayOptions struct {
	// Addr is the listen address (":2525"); required.
	Addr string
	// Certificate serves the listener's own certificate; required.
	Certificate func(*tls.ClientHelloInfo) (*tls.Certificate, error)
	// Clients verifies client certificates; required.
	Clients *ClientVerifier
	// Messages receives DATA (MailboxRelayService.RelayMessage); required.
	Messages MessageRelayer
	// Token is the relay service token the core authenticates the relay
	// with (CONCORD_RELAY_TOKEN); required. It is never logged.
	Token string
	// MaxConnections caps open relay connections. The relay has its own
	// connection budget, so a flood on the public ports cannot starve
	// Stalwart. Zero means DefaultRelayMaxConnections.
	MaxConnections int
}

// DefaultRelayMaxConnections is the default RelayOptions.MaxConnections.
const DefaultRelayMaxConnections = 200

// MessageRelayer is the part of corev1connect.MailboxRelayServiceClient the
// relay listener uses.
type MessageRelayer interface {
	RelayMessage(ctx context.Context) *connect.ClientStreamForClient[corev1.RelayMessageRequest, corev1.RelayMessageResponse]
}

func (o *RelayOptions) validate() error {
	var errs []error
	if o.Addr == "" {
		errs = append(errs, errors.New("relay address is required"))
	}
	if o.Certificate == nil {
		errs = append(errs, errors.New("relay certificate is required"))
	}
	if o.Clients == nil {
		errs = append(errs, errors.New("relay client verifier is required"))
	}
	if o.Messages == nil {
		errs = append(errs, errors.New("relay core client is required"))
	}
	if o.Token == "" {
		errs = append(errs, errors.New("relay token is required"))
	}
	return errors.Join(errs...)
}

// Outcomes of a relay connection, the label of
// concord_smtp_relay_connections_total. Every one but relayAccepted closes
// the connection in the TLS handshake.
const (
	relayAccepted          = "accepted"
	relayNoCertificate     = "no_certificate"
	relayUntrustedCert     = "untrusted_certificate"
	relayIdentityNotListed = "identity_not_allowed"
)

// ClientVerifier decides which TLS clients may use the mailbox relay: the
// certificate must chain to the configured CA bundle for client
// authentication, and carry an allowed identity. Identities are SPIFFE IDs
// (URI SANs, "spiffe://trust-domain/path") or DNS names (DNS SANs); the
// subject common name is never used.
type ClientVerifier struct {
	roots *x509.CertPool
	// spiffe and dns are the allowed identities, by kind.
	spiffe, dns []string
	clock       clock.Clock
}

// NewClientVerifier trusts the CAs in caPEM and allows the certificates that
// carry one of identities. A nil clk means the real clock. It fails for an
// empty bundle, no identity, or an identity that is not a SPIFFE URI or a
// plain DNS name (wildcards are refused: every client is named).
func NewClientVerifier(caPEM []byte, identities []string, clk clock.Clock) (*ClientVerifier, error) {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("smtpd: the client CA bundle holds no certificate")
	}
	if len(identities) == 0 {
		return nil, errors.New("smtpd: at least one allowed client identity is required")
	}
	if clk == nil {
		clk = clock.Real{}
	}
	verifier := &ClientVerifier{roots: roots, clock: clk}
	for _, raw := range identities {
		identity := strings.TrimSpace(raw)
		if strings.HasPrefix(identity, "spiffe://") {
			u, err := url.Parse(identity)
			if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path == "" {
				return nil, fmt.Errorf("smtpd: invalid SPIFFE identity %q: want spiffe://trust-domain/path", identity)
			}
			verifier.spiffe = append(verifier.spiffe, identity)
			continue
		}
		if !validDNSIdentity(identity) {
			return nil, fmt.Errorf("smtpd: invalid DNS identity %q: want a host name without wildcards", identity)
		}
		verifier.dns = append(verifier.dns, strings.ToLower(identity))
	}
	return verifier, nil
}

// LoadClientVerifier reads the CA bundle from caFile (see NewClientVerifier).
func LoadClientVerifier(caFile string, identities []string, clk clock.Clock) (*ClientVerifier, error) {
	pem, err := os.ReadFile(caFile) //nolint:gosec // operator-configured path
	if err != nil {
		return nil, fmt.Errorf("smtpd: read client CA bundle: %w", err)
	}
	return NewClientVerifier(pem, identities, clk)
}

// validDNSIdentity accepts a lower-case or mixed-case host name made of
// letters, digits, hyphens and dots, without wildcards or empty labels.
func validDNSIdentity(name string) bool {
	if name == "" || len(name) > 253 {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		if strings.ContainsFunc(label, func(c rune) bool { return !isHostnameChar(c) }) {
			return false
		}
	}
	return true
}

func isHostnameChar(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-'
}

// rejection is the error of a refused client; outcome is its metric label.
type rejection struct {
	outcome string
	message string
}

func (r *rejection) Error() string { return "smtpd: relay client refused: " + r.message }

// Verify checks the client certificate of a completed handshake and returns
// the outcome label. A non-nil error means the client is refused.
func (v *ClientVerifier) Verify(state *tls.ConnectionState) (string, error) {
	if len(state.PeerCertificates) == 0 {
		return relayNoCertificate, &rejection{relayNoCertificate, "no client certificate"}
	}
	leaf := state.PeerCertificates[0]
	intermediates := x509.NewCertPool()
	for _, cert := range state.PeerCertificates[1:] {
		intermediates.AddCert(cert)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots: v.roots, Intermediates: intermediates, CurrentTime: v.clock.Now(),
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err != nil {
		return relayUntrustedCert, &rejection{relayUntrustedCert, "certificate is not trusted"}
	}
	if !v.allows(leaf) {
		return relayIdentityNotListed, &rejection{relayIdentityNotListed, "identity is not allowed"}
	}
	return relayAccepted, nil
}

// allows reports whether cert carries an allowed SPIFFE ID or DNS name.
func (v *ClientVerifier) allows(cert *x509.Certificate) bool {
	for _, uri := range cert.URIs {
		if slices.Contains(v.spiffe, uri.String()) {
			return true
		}
	}
	for _, name := range cert.DNSNames {
		if slices.Contains(v.dns, strings.ToLower(name)) {
			return true
		}
	}
	return false
}

// tlsConfig is the relay listener configuration: TLS 1.3 only (both ends
// are Concord and Stalwart), the client certificate requested and verified
// by v in VerifyConnection, which also runs the metrics hook. Session
// tickets are off, so every connection performs a full handshake and every
// client certificate is checked at connect time.
func (v *ClientVerifier) tlsConfig(getCert func(*tls.ClientHelloInfo) (*tls.Certificate, error), report func(outcome string)) *tls.Config {
	return &tls.Config{
		MinVersion:             tls.VersionTLS13,
		GetCertificate:         getCert,
		ClientAuth:             tls.RequestClientCert,
		SessionTicketsDisabled: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			outcome, err := v.Verify(&state)
			report(outcome)
			return err
		},
	}
}

// relayUpstream is RelayMessage: relay mail, authenticated by the relay token.
type relayUpstream struct {
	stream *connect.ClientStreamForClient[corev1.RelayMessageRequest, corev1.RelayMessageResponse]
}

func (s *Server) openRelay(ctx context.Context) upstream {
	stream := s.relay.Messages.RelayMessage(ctx)
	authn.SetBearerToken(stream.RequestHeader(), s.relay.Token)
	return relayUpstream{stream: stream}
}

func (u relayUpstream) sendEnvelope(env *corev1.SubmitEnvelope) error {
	// The stream is not carried: mailbox mail is transactional.
	return u.stream.Send(&corev1.RelayMessageRequest{Frame: &corev1.RelayMessageRequest_Envelope{Envelope: &corev1.RelayEnvelope{ //nolint:wrapcheck // the Connect error carries the core reason
		MailFrom: env.GetMailFrom(), RcptTo: env.GetRcptTo(), IdempotencyKey: env.GetIdempotencyKey(),
	}}})
}

func (u relayUpstream) sendChunk(chunk []byte) error {
	return u.stream.Send(&corev1.RelayMessageRequest{Frame: &corev1.RelayMessageRequest_Chunk{Chunk: chunk}}) //nolint:wrapcheck // as above
}

func (u relayUpstream) closeAndReceive() (*corev1.SubmitMessageResponse, error) {
	resp, err := u.stream.CloseAndReceive()
	if err != nil {
		return nil, err //nolint:wrapcheck // the Connect error carries the core reason for errorReply
	}
	return &corev1.SubmitMessageResponse{MessageId: resp.Msg.GetMessageId(), Recipients: resp.Msg.GetRecipients()}, nil
}
