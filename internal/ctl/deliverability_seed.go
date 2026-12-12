package ctl

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/seedtest"
)

// Environment variables of "concordctl deliverability seed-test". The two
// credential variables hold JSON documents with secrets; they are never
// printed.
const (
	// EnvSeedIMAPCredentials is the seed mailboxes: a JSON array of
	// {name, host, port, user, password, address, authserv_id}.
	EnvSeedIMAPCredentials = "SEED_IMAP_CREDENTIALS" //nolint:gosec // the name of a variable, not a credential
	// EnvSeedSMTPCredentials is the sending credential of each pool: a JSON
	// object of pool name to {username, password}.
	EnvSeedSMTPCredentials = "SEED_SMTP_CREDENTIALS" //nolint:gosec // the name of a variable, not a credential
	// EnvSeedSMTPAddress is host:port of the SMTP submission service.
	EnvSeedSMTPAddress = "SEED_SMTP_ADDRESS"
	// EnvSeedFromDomain is the platform-owned seed sending domain.
	EnvSeedFromDomain = "SEED_FROM_DOMAIN"
)

// defaultMaxBadFraction is the share of a pool's seeds that may have the
// message in spam or missing: with the three consumer providers a single
// bad seed (one third) fails the pool; with five seeds one bad seed does not.
const defaultMaxBadFraction = 0.25

const seedTestUsage = `Usage: concordctl deliverability seed-test [flags]

Sends one tagged message per egress pool from the platform's seed domain to
the seed mailboxes (Gmail, Outlook, Yahoo, ...), finds it over IMAP and
prints a JSON report: per pool and seed the folder ("inbox", "spam",
"missing" or "other:<name>"), the SPF, DKIM, DMARC and ARC results from
Authentication-Results, whether the DKIM d= aligns with the From domain,
and the delivery latency.

Exit 0 when every pool passed, 1 when
  - a message that arrived is not SPF, DKIM and DMARC pass with an aligned
    DKIM signature (always), or
  - the share of a pool's seeds with it in spam or missing is above
    --max-bad-fraction, or
  - a message could not be sent or the configuration cannot run the test.

Flags:
  --pools tx,mkt,probation  egress pools to test; each needs a sender credential
  --timeout 5m              how long to wait for the messages to arrive
  --poll-interval 10s       pause between two looks into a seed mailbox
  --max-bad-fraction 0.25   allowed share of seeds in spam or missing, 0 to 1
  --delete=true             delete each test message from the seed mailbox after reading
  --from-domain <domain>    seed sending domain (or SEED_FROM_DOMAIN)
  --smtp-address host:port  SMTP submission, 465 or 587 (or SEED_SMTP_ADDRESS)

Environment (secrets, never printed):
  SEED_IMAP_CREDENTIALS  JSON array of seed accounts:
                         [{"name":"gmail","host":"imap.gmail.com","port":993,
                           "user":"...","password":"<app password>"}]
  SEED_SMTP_CREDENTIALS  JSON object of pool to sender credential:
                         {"tx":{"username":"...","password":"..."},"mkt":{...}}
`

// runSeedTest is the seed-inbox placement test.
func runSeedTest(ctx context.Context, args []string, sio IO, deps DeliverabilityDeps) int {
	fs := flag.NewFlagSet("seed-test", flag.ContinueOnError)
	fs.Usage = func() { printText(sio.Stderr, seedTestUsage) }
	poolList := fs.String("pools", "tx,mkt,probation", "comma-separated egress pools to test")
	timeout := fs.Duration("timeout", 5*time.Minute, "how long to wait for the messages to arrive")
	pollInterval := fs.Duration("poll-interval", 10*time.Second, "pause between two looks into a seed mailbox")
	maxBadFraction := fs.Float64("max-bad-fraction", defaultMaxBadFraction, "allowed share of seeds with the message in spam or missing")
	deleteAfterRead := fs.Bool("delete", true, "delete each test message from the seed mailbox after reading it")
	fromDomain := fs.String("from-domain", "", "platform-owned seed sending domain (default: "+EnvSeedFromDomain+")")
	smtpAddress := fs.String("smtp-address", "", "SMTP submission host:port (default: "+EnvSeedSMTPAddress+")")
	if code, ok := parseFlags(fs, args, 0, sio); !ok {
		return code
	}
	config, runner, err := buildSeedRun(sio, deps, seedFlags{
		pools: *poolList, fromDomain: *fromDomain, smtpAddress: *smtpAddress,
		timeout: *timeout, pollInterval: *pollInterval, maxBadFraction: *maxBadFraction, deleteAfterRead: *deleteAfterRead,
	})
	if err != nil {
		return usageError(sio, "seed-test", err.Error())
	}
	report, err := runner.Run(ctx, config)
	if err != nil {
		printText(sio.Stderr, "concordctl deliverability seed-test: "+err.Error()+"\n")
		return ExitError
	}
	encoded, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		printText(sio.Stderr, "concordctl deliverability seed-test: cannot encode the report\n")
		return ExitError
	}
	printText(sio.Stdout, string(encoded)+"\n")
	for _, failure := range report.Failures {
		printText(sio.Stderr, "FAIL  "+failure+"\n")
	}
	if !report.Passed {
		return ExitError
	}
	return ExitOK
}

// seedFlags are the parsed flags of seed-test.
type seedFlags struct {
	pools           string
	fromDomain      string
	smtpAddress     string
	timeout         time.Duration
	pollInterval    time.Duration
	maxBadFraction  float64
	deleteAfterRead bool
}

// buildSeedRun reads the flags and the secrets into a run configuration and
// the runner that executes it. Errors name the setting that is wrong, never
// a secret's value.
func buildSeedRun(sio IO, deps DeliverabilityDeps, flags seedFlags) (seedtest.Config, seedtest.Runner, error) {
	pools, err := parsePools(flags.pools)
	if err != nil {
		return seedtest.Config{}, seedtest.Runner{}, err
	}
	seeds, err := seedtest.ParseSeeds(lookupEnv(sio, EnvSeedIMAPCredentials))
	if err != nil {
		return seedtest.Config{}, seedtest.Runner{}, fmt.Errorf("%s: %w", EnvSeedIMAPCredentials, err)
	}
	domain := firstNonEmpty(flags.fromDomain, lookupEnv(sio, EnvSeedFromDomain))
	config := seedtest.Config{
		Pools: pools, Seeds: seeds, FromDomain: strings.ToLower(strings.TrimSuffix(domain, ".")),
		Deadline: flags.timeout, PollInterval: flags.pollInterval,
		DeleteAfterRead: flags.deleteAfterRead, MaxBadFraction: flags.maxBadFraction,
	}
	if err := config.Validate(); err != nil {
		return seedtest.Config{}, seedtest.Runner{}, fmt.Errorf("seed-test configuration: %w", err)
	}
	runner := seedtest.Runner{Sender: deps.SeedSender, Open: deps.SeedOpen}
	if runner.Open == nil {
		runner.Open = seedtest.IMAPDialer{}.Open
	}
	if runner.Sender == nil {
		sender, err := newSMTPSender(sio, pools, firstNonEmpty(flags.smtpAddress, lookupEnv(sio, EnvSeedSMTPAddress)))
		if err != nil {
			return seedtest.Config{}, seedtest.Runner{}, err
		}
		runner.Sender = sender
	}
	return config, runner, nil
}

// newSMTPSender builds the SMTP sender and checks that every pool has a
// credential, so a missing one is a usage error and not a failed send.
func newSMTPSender(sio IO, pools []seedtest.Pool, address string) (*seedtest.SMTPSender, error) {
	if address == "" {
		return nil, fmt.Errorf("give --smtp-address or %s", EnvSeedSMTPAddress)
	}
	credentials, err := seedtest.ParseSubmissionCredentials(lookupEnv(sio, EnvSeedSMTPCredentials))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", EnvSeedSMTPCredentials, err)
	}
	for _, pool := range pools {
		if _, ok := credentials[pool.Name]; !ok {
			return nil, fmt.Errorf("%s has no credential for pool %q", EnvSeedSMTPCredentials, pool.Name)
		}
	}
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, errors.New("the SMTP submission address must be host:port")
	}
	return &seedtest.SMTPSender{Address: address, Credentials: credentials, ImplicitTLS: port == seedtest.ImplicitTLSPort}, nil
}

// parsePools reads a comma-separated pool list; every pool gets the stream
// its traffic uses.
func parsePools(list string) ([]seedtest.Pool, error) {
	var pools []seedtest.Pool
	seen := map[string]bool{}
	for _, name := range strings.Split(list, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if seen[name] {
			return nil, fmt.Errorf("pool %q is listed twice", name)
		}
		seen[name] = true
		pools = append(pools, seedtest.Pool{Name: name, Stream: seedtest.StreamForPool(name)})
	}
	if len(pools) == 0 {
		return nil, errors.New("give at least one pool in --pools")
	}
	return pools, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
