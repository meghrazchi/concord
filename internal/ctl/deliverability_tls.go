package ctl

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/smtp"
	"strings"
	"time"
)

// startTLSPorts are the ports tls-expiry reaches through SMTP STARTTLS.
var startTLSPorts = map[string]bool{"25": true, "587": true}

// runTLSExpiry checks that the certificates of the MTA-STS host and other
// TLS endpoints verify and stay valid for at least --min-days.
func runTLSExpiry(ctx context.Context, args []string, sio IO, deps DeliverabilityDeps) int {
	fs := flag.NewFlagSet("tls-expiry", flag.ContinueOnError)
	minDays := fs.Int("min-days", 14, "fail when a certificate expires within this many days")
	zone := fs.String("zone", "", "platform zone: checks mta-sts.<zone>:443")
	var hosts stringList
	fs.Var(&hosts, "host", "host:port to check (repeatable; ports 25 and 587 use STARTTLS)")
	timeout := fs.Duration("timeout", 20*time.Second, "timeout of one handshake")
	if code, ok := parseFlags(fs, args, 0, sio); !ok {
		return code
	}
	targets := []string(hosts)
	if z := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(*zone), ".")); z != "" {
		targets = append([]string{"mta-sts." + z + ":443"}, targets...)
	}
	if len(targets) == 0 || *minDays < 0 {
		return usageError(sio, "tls-expiry", "give --zone or at least one --host, and a --min-days of 0 or more")
	}
	rep := &checkReport{w: sio.Stdout}
	for _, t := range targets {
		host, port, err := net.SplitHostPort(t)
		if err != nil || host == "" || port == "" {
			return usageError(sio, "tls-expiry", fmt.Sprintf("%q is not host:port", t))
		}
		checkExpiry(ctx, rep, deps, host, port, *minDays, *timeout)
	}
	return rep.done()
}

func checkExpiry(ctx context.Context, rep *checkReport, deps DeliverabilityDeps, host, port string, minDays int, timeout time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	target := net.JoinHostPort(host, port)
	notAfter, err := probeTLS(ctx, deps, host, port)
	if err != nil {
		rep.fail(target+": TLS check failed: "+err.Error(), "fix the endpoint's certificate or TLS service")
		return
	}
	left := notAfter.Sub(deps.Now())
	days := int(left.Hours() / 24)
	if left < time.Duration(minDays)*24*time.Hour {
		rep.fail(fmt.Sprintf("%s: certificate chain expires %s (%d days left, minimum %d)",
			target, notAfter.UTC().Format(time.RFC3339), days, minDays),
			"renew the certificate (cert-manager: check the Certificate and its ACME challenge)")
		return
	}
	rep.ok("%s: certificate chain valid until %s (%d days)", target, notAfter.UTC().Format(time.DateOnly), days)
}

// probeTLS completes a verified TLS handshake (STARTTLS on the SMTP ports)
// and returns the earliest expiry of the verified chain.
func probeTLS(ctx context.Context, deps DeliverabilityDeps, host, port string) (time.Time, error) {
	cfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, RootCAs: deps.TLSRoots}
	conn, err := deps.Dial(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return time.Time{}, errors.New("connect failed")
	}
	defer func() { _ = conn.Close() }() //nolint:gosec // close error is not actionable
	if dl, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(dl); err != nil {
			return time.Time{}, errors.New("connect failed")
		}
	}
	var state tls.ConnectionState
	if startTLSPorts[port] {
		c, err := smtp.NewClient(conn, host)
		if err != nil {
			return time.Time{}, errors.New("no SMTP greeting")
		}
		if err := c.StartTLS(cfg); err != nil {
			return time.Time{}, fmt.Errorf("STARTTLS: %w", err)
		}
		state, _ = c.TLSConnectionState()
		_ = c.Quit() //nolint:errcheck,gosec // the certificate is read; a failed QUIT changes nothing
	} else {
		tc := tls.Client(conn, cfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			return time.Time{}, fmt.Errorf("handshake: %w", err)
		}
		state = tc.ConnectionState()
	}
	if len(state.VerifiedChains) == 0 {
		return time.Time{}, errors.New("no verified certificate chain")
	}
	notAfter := state.VerifiedChains[0][0].NotAfter
	for _, c := range state.VerifiedChains[0][1:] {
		if c.NotAfter.Before(notAfter) {
			notAfter = c.NotAfter
		}
	}
	return notAfter, nil
}
