// Package smtp is the SMTP relay driver of transport.Transport: it hands
// messages to a smarthost (KumoMTA in production) over plain SMTP, STARTTLS
// or implicit TLS, with optional AUTH PLAIN, and reports a result per
// recipient.
package smtp

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/emersion/go-sasl"
	gosmtp "github.com/emersion/go-smtp"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/transport"
)

// TLSMode selects how the connection to the relay is secured
// (CONCORD_RELAY_TLS).
type TLSMode string

// TLS modes.
const (
	TLSNone     TLSMode = "none"
	TLSStartTLS TLSMode = "starttls"
	TLSImplicit TLSMode = "tls"
)

// Default timeouts.
const (
	DefaultDialTimeout       = 10 * time.Second
	DefaultCommandTimeout    = 1 * time.Minute
	DefaultSubmissionTimeout = 5 * time.Minute
)

// Config configures the relay client.
type Config struct {
	// Addr is the relay host:port (CONCORD_RELAY_ADDR).
	Addr string
	// TLS is the connection security (CONCORD_RELAY_TLS); empty means
	// TLSNone.
	TLS TLSMode
	// Username and Password enable AUTH PLAIN when Username is set
	// (CONCORD_RELAY_USERNAME, CONCORD_RELAY_PASSWORD). AUTH is refused on a
	// connection without TLS unless AllowInsecureAuth is set.
	Username string
	// Password is the AUTH PLAIN password.
	Password string
	// AllowInsecureAuth permits AUTH over a plain connection (local
	// development and tests only).
	AllowInsecureAuth bool
	// HelloName is the EHLO name; empty means "localhost".
	HelloName string
	// TLSConfig overrides the TLS client configuration (tests); nil uses the
	// system roots with the relay host name.
	TLSConfig *tls.Config
	// DialTimeout bounds connecting (and the TLS handshake).
	DialTimeout time.Duration
	// CommandTimeout bounds each command reply.
	CommandTimeout time.Duration
	// SubmissionTimeout bounds the reply to the end of DATA.
	SubmissionTimeout time.Duration
}

// Relay is a transport.Transport that opens one connection per message. It
// is safe for concurrent use.
type Relay struct {
	cfg    Config
	host   string
	dialer net.Dialer
}

var _ transport.Transport = (*Relay)(nil)

// ErrUnreachable wraps every failure that prevented any recipient from being
// attempted; it matches model.ErrUnavailable.
var ErrUnreachable = fmt.Errorf("smtp relay unreachable: %w", model.ErrUnavailable)

// New validates cfg and returns a relay client.
func New(cfg Config) (*Relay, error) {
	host, port, err := net.SplitHostPort(cfg.Addr)
	if err != nil || host == "" || port == "" {
		return nil, model.Invalid("relay_addr", "must be host:port")
	}
	switch cfg.TLS {
	case "":
		cfg.TLS = TLSNone
	case TLSNone, TLSStartTLS, TLSImplicit:
	default:
		return nil, model.Invalid("relay_tls", "must be none, starttls or tls")
	}
	if cfg.Username != "" && cfg.TLS == TLSNone && !cfg.AllowInsecureAuth {
		return nil, model.Invalid("relay_tls", "AUTH requires starttls or tls")
	}
	if cfg.HelloName == "" {
		cfg.HelloName = "localhost"
	}
	cfg.DialTimeout = orDefault(cfg.DialTimeout, DefaultDialTimeout)
	cfg.CommandTimeout = orDefault(cfg.CommandTimeout, DefaultCommandTimeout)
	cfg.SubmissionTimeout = orDefault(cfg.SubmissionTimeout, DefaultSubmissionTimeout)
	return &Relay{cfg: cfg, host: host, dialer: net.Dialer{Timeout: cfg.DialTimeout}}, nil
}

// quietly runs a cleanup whose error cannot change the outcome (QUIT after
// the result is known, closing a failed connection).
func quietly(f func() error) {
	if err := f(); err != nil {
		return
	}
}

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

func (r *Relay) tlsConfig() *tls.Config {
	if r.cfg.TLSConfig != nil {
		return r.cfg.TLSConfig.Clone()
	}
	return &tls.Config{ServerName: r.host, MinVersion: tls.VersionTLS12}
}

// Send implements transport.Transport.
func (r *Relay) Send(ctx context.Context, env transport.Envelope, msg []byte) ([]transport.Result, error) {
	if len(env.To) == 0 {
		return nil, model.Invalid("to", "at least one recipient is required")
	}
	client, err := r.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer quietly(client.Close)
	// Abort the session when ctx ends; the connection deadline bounds it too.
	stop := context.AfterFunc(ctx, func() { quietly(client.Close) })
	defer stop()

	if err := client.Mail(env.From, nil); err != nil {
		return envelopeFailure(env.To, err)
	}
	results := make([]transport.Result, len(env.To))
	accepted := make([]int, 0, len(env.To))
	for i, rcpt := range env.To {
		if err := client.Rcpt(rcpt, nil); err != nil {
			res, ferr := recipientFailure(rcpt, err)
			if ferr != nil {
				return nil, ferr
			}
			results[i] = res
			continue
		}
		accepted = append(accepted, i)
	}
	if len(accepted) == 0 {
		quietly(client.Quit)
		return results, nil
	}
	final := r.data(client, msg)
	for _, i := range accepted {
		final.Recipient = env.To[i]
		results[i] = final
	}
	quietly(client.Quit)
	return results, nil
}

// data sends the message and returns the result shared by every accepted
// recipient.
func (r *Relay) data(c *gosmtp.Client, msg []byte) transport.Result {
	w, err := c.Data()
	if err == nil {
		if _, err = w.Write(msg); err == nil {
			err = w.Close()
		}
	}
	if err == nil {
		return transport.Result{Outcome: transport.OutcomeSent, Code: 250, Detail: "accepted by relay"}
	}
	var se *gosmtp.SMTPError
	if errors.As(err, &se) {
		return fromSMTPError(se)
	}
	// The connection broke mid-transfer: the relay may or may not have the
	// message. Retrying is safe (receivers de-duplicate by Message-ID).
	return transport.Result{Outcome: transport.OutcomeDeferred, Detail: "connection lost during DATA"}
}

func (r *Relay) connect(ctx context.Context) (*gosmtp.Client, error) {
	conn, err := r.dialer.DialContext(ctx, "tcp", r.cfg.Addr)
	if err != nil {
		return nil, fmt.Errorf("%w: dial: %w", ErrUnreachable, err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			quietly(conn.Close)
			return nil, fmt.Errorf("%w: deadline: %w", ErrUnreachable, err)
		}
	}
	client, err := r.secure(ctx, conn)
	if err != nil {
		quietly(conn.Close)
		return nil, fmt.Errorf("%w: tls: %w", ErrUnreachable, err)
	}
	client.CommandTimeout, client.SubmissionTimeout = r.cfg.CommandTimeout, r.cfg.SubmissionTimeout
	err = client.Hello(r.cfg.HelloName)
	if err == nil && r.cfg.Username != "" {
		err = client.Auth(sasl.NewPlainClient("", r.cfg.Username, r.cfg.Password))
	}
	if err != nil {
		quietly(client.Close)
		return nil, fmt.Errorf("%w: session setup: %w", ErrUnreachable, err)
	}
	return client, nil
}

// secure wraps conn according to the TLS mode. For STARTTLS the pre-TLS EHLO
// uses the library default name; the configured name is sent after TLS.
func (r *Relay) secure(ctx context.Context, conn net.Conn) (*gosmtp.Client, error) {
	switch r.cfg.TLS {
	case TLSImplicit:
		tc := tls.Client(conn, r.tlsConfig())
		hctx, cancel := context.WithTimeout(ctx, r.cfg.DialTimeout)
		defer cancel()
		if err := tc.HandshakeContext(hctx); err != nil {
			return nil, fmt.Errorf("handshake: %w", err)
		}
		return gosmtp.NewClient(tc), nil
	case TLSStartTLS:
		c, err := gosmtp.NewClientStartTLS(conn, r.tlsConfig())
		if err != nil {
			return nil, fmt.Errorf("starttls: %w", err)
		}
		return c, nil
	default:
		return gosmtp.NewClient(conn), nil
	}
}

// envelopeFailure applies a MAIL FROM rejection to every recipient. Without
// an SMTP reply the whole attempt failed.
func envelopeFailure(to []string, err error) ([]transport.Result, error) {
	var se *gosmtp.SMTPError
	if !errors.As(err, &se) {
		return nil, fmt.Errorf("%w: MAIL FROM: %w", ErrUnreachable, err)
	}
	res := fromSMTPError(se)
	out := make([]transport.Result, len(to))
	for i, rcpt := range to {
		res.Recipient = rcpt
		out[i] = res
	}
	return out, nil
}

func recipientFailure(rcpt string, err error) (transport.Result, error) {
	var se *gosmtp.SMTPError
	if !errors.As(err, &se) {
		return transport.Result{}, fmt.Errorf("%w: RCPT TO: %w", ErrUnreachable, err)
	}
	res := fromSMTPError(se)
	res.Recipient = rcpt
	return res, nil
}

func fromSMTPError(se *gosmtp.SMTPError) transport.Result {
	res := transport.Result{
		Outcome: transport.OutcomeForCode(se.Code),
		Code:    se.Code,
		Detail:  transport.SanitizeDetail(se.Message),
	}
	if ec := se.EnhancedCode; ec[0] > 0 {
		res.Enhanced = strconv.Itoa(ec[0]) + "." + strconv.Itoa(ec[1]) + "." + strconv.Itoa(ec[2])
	}
	if res.Outcome == transport.OutcomeSent { // 2xx reported as an error: treat as temporary
		res.Outcome = transport.OutcomeDeferred
	}
	return res
}
