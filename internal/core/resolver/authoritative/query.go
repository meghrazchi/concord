package authoritative

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/miekg/dns"
)

const (
	// ednsBufferSize is the UDP payload size announced in EDNS0: below the
	// common path MTU, so answers are not fragmented (DNS flag day 2020).
	ednsBufferSize = 1232
	// maxResponseBytes bounds a response; a larger one is not read further
	// and counts as a bad answer.
	maxResponseBytes = 16 << 10
	// maxRecordsPerSection bounds the records one section may carry.
	maxRecordsPerSection = 64
	// maxStrayResponses is how many datagrams that do not answer the query
	// (wrong ID or question) are skipped before the server is given up on.
	maxStrayResponses = 4
)

var (
	errStray        = errors.New("authoritative: response does not answer the query")
	errBadResponse  = errors.New("authoritative: bad response")
	errServerRcode  = errors.New("authoritative: nameserver answered with an error code")
	errNotAuthority = errors.New("authoritative: nameserver is not authoritative for the name")
)

// query asks one nameserver for name and returns its parsed answer.
func (l *run) query(ctx context.Context, server nameserver, name string, qtype uint16) (*answer, error) {
	msg, err := newQuery(name, qtype)
	if err != nil {
		return nil, err
	}
	resp, err := l.exchange(ctx, "udp", server, msg)
	if err == nil && resp.Truncated {
		resp, err = l.exchange(ctx, "tcp", server, msg)
	}
	if err != nil {
		return nil, err
	}
	return parseAnswer(resp, name, qtype)
}

// exchange sends msg over network and returns the validated response, and
// records the query's outcome and latency.
func (l *run) exchange(ctx context.Context, network string, server nameserver, msg *dns.Msg) (*dns.Msg, error) {
	if err := l.spend(ctx); err != nil {
		return nil, err
	}
	start := time.Now()
	resp, err := l.exchangeOnce(ctx, network, server, msg)
	l.r.metrics.queries(ctx, outcomeOf(err), time.Since(start))
	return resp, err
}

func (l *run) exchangeOnce(ctx context.Context, network string, server nameserver, msg *dns.Msg) (*dns.Msg, error) {
	ctx, cancel := context.WithTimeout(ctx, l.r.limits.queryTimeout)
	defer cancel()
	dialer := net.Dialer{Control: l.r.policy.Control}
	conn, err := dialer.DialContext(ctx, network, l.r.endpoint(server.host, server.addr))
	if err != nil {
		return nil, fmt.Errorf("authoritative: connect: %w", err)
	}
	defer closeQuietly(conn)
	stop := context.AfterFunc(ctx, func() { closeQuietly(conn) })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return nil, fmt.Errorf("authoritative: set deadline: %w", err)
		}
	}
	dnsConn := &dns.Conn{Conn: conn, UDPSize: ednsBufferSize}
	if err := dnsConn.WriteMsg(msg); err != nil {
		return nil, fmt.Errorf("authoritative: send query: %w", err)
	}
	for range maxStrayResponses + 1 {
		resp, err := dnsConn.ReadMsg()
		if err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("authoritative: read response: %w", ctx.Err())
			}
			return nil, fmt.Errorf("authoritative: read response: %w", err)
		}
		switch err := validateResponse(msg, resp); {
		case err == nil:
			return resp, nil
		case network == "tcp":
			// A stream has one peer and one conversation: no stray data.
			return nil, err
		}
	}
	return nil, errStray
}

// closeQuietly closes conn; a failed close of a connection that is finished
// with changes nothing for the caller.
func closeQuietly(conn net.Conn) {
	if err := conn.Close(); err != nil {
		return
	}
}

// newQuery builds the query: RD=0 (the server is authoritative, there is
// nothing to recurse), a random ID, one question, EDNS0.
func newQuery(name string, qtype uint16) (*dns.Msg, error) {
	var raw [2]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, fmt.Errorf("authoritative: random query ID: %w", err)
	}
	msg := new(dns.Msg)
	msg.Id = binary.BigEndian.Uint16(raw[:])
	msg.RecursionDesired = false
	msg.Question = []dns.Question{{Name: name, Qtype: qtype, Qclass: dns.ClassINET}}
	msg.SetEdns0(ednsBufferSize, false)
	return msg, nil
}

// validateResponse rejects what cannot be the answer to query: a different
// ID or question (spoofing, a late answer to another query), a message that
// is not a response, or one over the size bound.
func validateResponse(query, resp *dns.Msg) error {
	switch {
	case resp.Id != query.Id, !resp.Response, resp.Opcode != dns.OpcodeQuery:
		return errStray
	case len(resp.Question) != 1:
		return errStray
	}
	asked, got := query.Question[0], resp.Question[0]
	if !dns.IsFqdn(got.Name) || !equalNames(asked.Name, got.Name) || asked.Qtype != got.Qtype || asked.Qclass != got.Qclass {
		return errStray
	}
	if resp.Len() > maxResponseBytes ||
		len(resp.Answer) > maxRecordsPerSection || len(resp.Ns) > maxRecordsPerSection || len(resp.Extra) > maxRecordsPerSection {
		return errBadResponse
	}
	return nil
}

func equalNames(a, b string) bool { return dns.CanonicalName(a) == dns.CanonicalName(b) }

// outcomeOf classifies a query error for the metrics.
func outcomeOf(err error) string {
	var netErr net.Error
	switch {
	case err == nil:
		return outcomeAnswered
	case errors.Is(err, errBudget):
		return outcomeBudget
	case errors.As(err, &netErr) && netErr.Timeout(), errors.Is(err, context.DeadlineExceeded):
		return outcomeTimeout
	case errors.Is(err, errStray), errors.Is(err, errBadResponse):
		return outcomeBadResponse
	default:
		return outcomeNetworkError
	}
}
