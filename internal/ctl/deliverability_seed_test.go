package ctl_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/textproto"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/ctl"
	"github.com/meghrazchi/concord/internal/seedtest"
)

const (
	seedIMAPSecret = `[{"name":"gmail","host":"imap.gmail.example","user":"seed@gmail.example","password":"imap-secret-1"},` +
		`{"name":"yahoo","host":"imap.yahoo.example","user":"seed@yahoo.example","password":"imap-secret-2"}]`
	seedSMTPSecret = `{"tx":{"username":"u1","password":"smtp-secret-1"},"mkt":{"username":"u2","password":"smtp-secret-2"}}`
	seedPassing    = "mx.example.net; dkim=pass header.d=concord.example; spf=pass smtp.mailfrom=concord.example; dmarc=pass"
)

type seedSender struct{ err error }

func (s seedSender) Send(context.Context, seedtest.Outgoing) error { return s.err }

type seedBox struct {
	folder string
	auth   string
}

func (b seedBox) Folders(context.Context) ([]seedtest.Folder, error) {
	return []seedtest.Folder{{Name: "INBOX"}, {Name: "Spam", Attributes: []string{`\Junk`}}}, nil
}

func (b seedBox) Find(_ context.Context, folder, _ string) (*seedtest.FoundMessage, error) {
	if folder != b.folder {
		return nil, seedtest.ErrNotFound
	}
	header := textproto.MIMEHeader{}
	header.Add("Authentication-Results", b.auth)
	return &seedtest.FoundMessage{ID: 1, Header: header}, nil
}

func (seedBox) Delete(context.Context, string, *seedtest.FoundMessage) error { return nil }
func (seedBox) Close() error                                                 { return nil }

func seedHarness(t *testing.T, sender seedtest.Sender, boxes map[string]seedBox) deliv {
	t.Helper()
	return deliv{
		t: t,
		deps: &ctl.DeliverabilityDeps{
			SeedSender: sender,
			SeedOpen: func(_ context.Context, seed seedtest.Seed) (seedtest.Mailbox, error) {
				box, ok := boxes[seed.Name]
				if !ok {
					return nil, errors.New("sign in failed")
				}
				return box, nil
			},
		},
		env: map[string]string{
			ctl.EnvSeedIMAPCredentials: seedIMAPSecret,
			ctl.EnvSeedSMTPCredentials: seedSMTPSecret,
			ctl.EnvSeedFromDomain:      "concord.example",
		},
	}
}

var seedFast = []string{"--pools", "tx,mkt", "--timeout", "200ms", "--poll-interval", "10ms"}

func TestSeedTestPassesAndPrintsAJSONReport(t *testing.T) {
	t.Parallel()
	inbox := seedBox{folder: "INBOX", auth: seedPassing}
	harness := seedHarness(t, seedSender{}, map[string]seedBox{"gmail": inbox, "yahoo": inbox})
	code, out, errOut := harness.run(append([]string{"seed-test"}, seedFast...)...)
	assert.Equal(t, ctl.ExitOK, code, errOut)
	assert.Empty(t, errOut)

	var report seedtest.Report
	require.NoError(t, json.Unmarshal([]byte(out), &report), out)
	assert.True(t, report.Passed)
	require.Len(t, report.Pools, 2)
	assert.Equal(t, "marketing", report.Pools[1].Stream)
	assert.Equal(t, "inbox", report.Pools[0].Seeds[0].Folder)
	for _, secret := range []string{"imap-secret", "smtp-secret", "seed@gmail.example"} {
		assert.NotContains(t, out+errOut, secret, "the report carries no credential or address")
	}
}

func TestSeedTestExitCodes(t *testing.T) {
	t.Parallel()
	inbox := seedBox{folder: "INBOX", auth: seedPassing}
	spam := seedBox{folder: "Spam", auth: seedPassing}
	failingAuth := seedBox{folder: "INBOX", auth: "mx.example.net; dkim=fail; spf=pass; dmarc=fail"}
	cases := []struct {
		name    string
		sender  seedtest.Sender
		boxes   map[string]seedBox
		extra   []string
		code    int
		inError string
	}{
		{"one of two in spam fails at the default threshold", seedSender{}, map[string]seedBox{"gmail": inbox, "yahoo": spam}, nil, ctl.ExitError, "spam or missing"},
		{"one of two in spam passes at threshold 0.5", seedSender{}, map[string]seedBox{"gmail": inbox, "yahoo": spam}, []string{"--max-bad-fraction", "0.5"}, ctl.ExitOK, ""},
		{"a missing seed fails", seedSender{}, map[string]seedBox{"gmail": inbox}, nil, ctl.ExitError, "spam or missing"},
		{"failed authentication fails at threshold 1", seedSender{}, map[string]seedBox{"gmail": inbox, "yahoo": failingAuth}, []string{"--max-bad-fraction", "1"}, ctl.ExitError, "not pass and aligned"},
		{"a send failure fails", seedSender{err: errors.New("refused")}, map[string]seedBox{"gmail": inbox, "yahoo": inbox}, nil, ctl.ExitError, "was not sent"},
	}
	for _, tc := range cases {
		harness := seedHarness(t, tc.sender, tc.boxes)
		code, out, errOut := harness.run(append(append([]string{"seed-test"}, seedFast...), tc.extra...)...)
		assert.Equal(t, tc.code, code, tc.name+": "+errOut)
		assert.True(t, json.Valid([]byte(out)), tc.name)
		assert.Contains(t, errOut, tc.inError, tc.name)
	}
}

func TestSeedTestUsageErrors(t *testing.T) {
	t.Parallel()
	inbox := map[string]seedBox{"gmail": {folder: "INBOX", auth: seedPassing}}
	cases := []struct {
		name   string
		env    map[string]string
		args   []string
		inText string
	}{
		{"no IMAP secret", map[string]string{ctl.EnvSeedFromDomain: "concord.example"}, nil, "SEED_IMAP_CREDENTIALS"},
		{"malformed IMAP secret", map[string]string{ctl.EnvSeedIMAPCredentials: "{imap-secret-1", ctl.EnvSeedFromDomain: "c.example"}, nil, "not valid JSON"},
		{"no domain", map[string]string{ctl.EnvSeedIMAPCredentials: seedIMAPSecret}, nil, "seed sending domain"},
		{"no pools", nil, []string{"--pools", " , "}, "at least one pool"},
		{"pool twice", nil, []string{"--pools", "tx,tx"}, "listed twice"},
		{"bad threshold", nil, []string{"--max-bad-fraction", "2"}, "between 0 and 1"},
		{"bad deadline", nil, []string{"--timeout", "0s"}, "positive"},
		{"unknown flag", nil, []string{"--nope"}, "not defined"},
	}
	for _, tc := range cases {
		harness := seedHarness(t, seedSender{}, inbox)
		if tc.env != nil {
			harness.env = tc.env
		}
		code, out, errOut := harness.run(append([]string{"seed-test"}, tc.args...)...)
		assert.Equal(t, ctl.ExitUsage, code, tc.name)
		assert.Empty(t, out, tc.name)
		assert.Contains(t, errOut, tc.inText, tc.name)
		assert.NotContains(t, errOut, "imap-secret", tc.name+": a secret leaked into the error")
	}
}

func TestSeedTestChecksTheSubmissionConfiguration(t *testing.T) {
	t.Parallel()
	base := map[string]string{ctl.EnvSeedIMAPCredentials: seedIMAPSecret, ctl.EnvSeedFromDomain: "concord.example"}
	cases := []struct {
		name   string
		env    map[string]string
		args   []string
		inText string
	}{
		{"no address", map[string]string{ctl.EnvSeedSMTPCredentials: seedSMTPSecret}, nil, "--smtp-address"},
		{"no credentials", map[string]string{ctl.EnvSeedSMTPAddress: "smtp.example:465"}, nil, "SEED_SMTP_CREDENTIALS"},
		{"a pool without credential", map[string]string{ctl.EnvSeedSMTPAddress: "smtp.example:465", ctl.EnvSeedSMTPCredentials: seedSMTPSecret}, []string{"--pools", "probation"}, `no credential for pool "probation"`},
	}
	for _, tc := range cases {
		env := map[string]string{}
		for k, v := range base {
			env[k] = v
		}
		for k, v := range tc.env {
			env[k] = v
		}
		harness := deliv{t: t, deps: &ctl.DeliverabilityDeps{}, env: env}
		code, _, errOut := harness.run(append([]string{"seed-test"}, tc.args...)...)
		assert.Equal(t, ctl.ExitUsage, code, tc.name)
		assert.Contains(t, errOut, tc.inText, tc.name)
		assert.NotContains(t, errOut, "smtp-secret", tc.name)
	}
}
