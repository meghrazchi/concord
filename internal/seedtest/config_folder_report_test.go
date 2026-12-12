package seedtest_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/seedtest"
)

func TestFolderLabels(t *testing.T) {
	t.Parallel()
	cases := []struct {
		folder seedtest.Folder
		label  string
	}{
		{seedtest.Folder{Name: "INBOX"}, "inbox"},
		{seedtest.Folder{Name: "Inbox"}, "inbox"},
		{seedtest.Folder{Name: "[Gmail]/Spam", Attributes: []string{`\HasNoChildren`, `\Junk`}}, "spam"},
		{seedtest.Folder{Name: "Junk Email"}, "spam"},
		{seedtest.Folder{Name: "Junk"}, "spam"},
		{seedtest.Folder{Name: "Bulk"}, "spam"},
		{seedtest.Folder{Name: "Bulk Mail"}, "spam"},
		{seedtest.Folder{Name: "Spam"}, "spam"},
		{seedtest.Folder{Name: "Quarantine", Attributes: []string{`\JUNK`}}, "spam"},
		{seedtest.Folder{Name: "Promotions"}, "other:Promotions"},
		{seedtest.Folder{Name: "Archive"}, "other:Archive"},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.label, tc.folder.Label(), tc.folder.Name)
	}
}

func TestSkippedFoldersAreNotSearched(t *testing.T) {
	t.Parallel()
	for _, attribute := range []string{`\Sent`, `\Drafts`, `\Trash`, `\All`, `\Flagged`, `\Noselect`, `\NonExistent`, `\sent`} {
		assert.False(t, seedtest.Folder{Name: "X", Attributes: []string{attribute}}.Searchable(), attribute)
	}
	assert.True(t, seedtest.Folder{Name: "INBOX", Attributes: []string{`\HasNoChildren`}}.Searchable())
}

func TestSeedsFormatWithoutTheirPassword(t *testing.T) {
	t.Parallel()
	seeds, err := seedtest.ParseSeeds(`[{"name":"gmail","host":"imap.gmail.com","user":"seed@gmail.example","password":"hunter2-secret"}]`)
	require.NoError(t, err)
	for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
		assert.NotContains(t, fmt.Sprintf(format, seeds[0]), "hunter2")
		assert.NotContains(t, fmt.Sprintf(format, &seeds[0]), "hunter2")
	}
	credentials, err := seedtest.ParseSubmissionCredentials(`{"tx":{"username":"u","password":"hunter2-secret"}}`)
	require.NoError(t, err)
	assert.NotContains(t, fmt.Sprintf("%v %+v %#v", credentials["tx"], credentials["tx"], credentials["tx"]), "hunter2")
}

func TestParseSeeds(t *testing.T) {
	t.Parallel()
	seeds, err := seedtest.ParseSeeds(`[
	  {"name":"gmail","host":"imap.gmail.com","user":"seed@gmail.example","password":"p1","authserv_id":"MX.Google.com"},
	  {"name":"outlook","host":"outlook.office365.com","port":993,"user":"login","password":"p2","address":"seed@outlook.example"}]`)
	require.NoError(t, err)
	require.Len(t, seeds, 2)
	assert.Equal(t, "imap.gmail.com:993", seeds[0].IMAPAddress, "the port defaults to 993")
	assert.Equal(t, "seed@gmail.example", seeds[0].Address, "the address defaults to the user")
	assert.Equal(t, "mx.google.com", seeds[0].AuthservID)
	assert.Equal(t, "seed@outlook.example", seeds[1].Address)
	assert.Equal(t, "login", seeds[1].Username)
}

func TestParseSeedsRefusesBadConfiguration(t *testing.T) {
	t.Parallel()
	good := `{"name":"gmail","host":"imap.gmail.com","user":"seed@gmail.example","password":"s3cret-value"}`
	cases := map[string]string{
		"empty":              ``,
		"not json":           `nope s3cret-value`,
		"no accounts":        `[]`,
		"unknown field":      `[{"name":"a","host":"h","user":"u@x.example","password":"s3cret-value","extra":1}]`,
		"trailing data":      `[` + good + `] x`,
		"bad name":           `[{"name":"Gmail!","host":"h","user":"u@x.example","password":"s3cret-value"}]`,
		"host with a path":   `[{"name":"a","host":"h/x","user":"u@x.example","password":"s3cret-value"}]`,
		"no host":            `[{"name":"a","user":"u@x.example","password":"s3cret-value"}]`,
		"port out of range":  `[{"name":"a","host":"h","port":70000,"user":"u@x.example","password":"s3cret-value"}]`,
		"no password":        `[{"name":"a","host":"h","user":"u@x.example"}]`,
		"user is no address": `[{"name":"a","host":"h","user":"login","password":"s3cret-value"}]`,
		"address with CRLF":  `[{"name":"a","host":"h","user":"u@x.example","password":"s3cret-value","address":"a@b\r\nBcc: x@y"}]`,
		"duplicate name":     `[` + good + `,` + good + `]`,
		"too large":          `[` + strings.Repeat(" ", 70_000) + good + `]`,
	}
	for name, raw := range cases {
		_, err := seedtest.ParseSeeds(raw)
		require.Error(t, err, name)
		assert.NotContains(t, err.Error(), "s3cret-value", name+": the error leaks a secret")
	}
}

func TestParseSubmissionCredentials(t *testing.T) {
	t.Parallel()
	credentials, err := seedtest.ParseSubmissionCredentials(`{"tx":{"username":"a","password":"b"},"mkt":{"username":"c","password":"d"}}`)
	require.NoError(t, err)
	assert.Len(t, credentials, 2)
	for _, raw := range []string{``, `[]`, `{"tx":{"username":"a"}}`, `{"Bad Pool":{"username":"a","password":"b"}}`, `{"tx":{"username":"a","password":"b","x":1}}`} {
		_, err := seedtest.ParseSubmissionCredentials(raw)
		assert.Error(t, err, raw)
	}
}

func placement(seed, folder string, auth *seedtest.AuthSummary) seedtest.SeedPlacement {
	placed := seedtest.SeedPlacement{Seed: seed, Folder: folder, Auth: auth}
	if auth != nil {
		placed.AuthPassed = auth.Passed()
	}
	return placed
}

var (
	passingAuth = &seedtest.AuthSummary{SPF: "pass", DKIM: "pass", DMARC: "pass", ARC: "none", DKIMAligned: true, DKIMDomain: "concord.example"}
	failingAuth = &seedtest.AuthSummary{SPF: "pass", DKIM: "fail", DMARC: "fail", ARC: "none"}
)

func TestReportVerdict(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		pool      seedtest.PoolReport
		threshold float64
		passed    bool
		fraction  float64
		failure   string
	}{
		{
			name: "all in the inbox with authentication",
			pool: seedtest.PoolReport{Pool: "tx", Seeds: []seedtest.SeedPlacement{
				placement("gmail", "inbox", passingAuth), placement("outlook", "inbox", passingAuth),
			}},
			threshold: 0.25, passed: true,
		},
		{
			name: "one of three in spam is above 25 percent",
			pool: seedtest.PoolReport{Pool: "tx", Seeds: []seedtest.SeedPlacement{
				placement("gmail", "inbox", passingAuth), placement("outlook", "inbox", passingAuth), placement("yahoo", "spam", passingAuth),
			}},
			threshold: 0.25, fraction: 1.0 / 3, failure: "1 of 3 seeds have it in spam or missing",
		},
		{
			name: "one of five missing is allowed at 25 percent",
			pool: seedtest.PoolReport{Pool: "tx", Seeds: []seedtest.SeedPlacement{
				placement("a", "inbox", passingAuth), placement("b", "inbox", passingAuth), placement("c", "inbox", passingAuth),
				placement("d", "inbox", passingAuth), placement("e", "missing", nil),
			}},
			threshold: 0.25, passed: true, fraction: 0.2,
		},
		{
			name: "exactly at the threshold passes",
			pool: seedtest.PoolReport{Pool: "tx", Seeds: []seedtest.SeedPlacement{
				placement("a", "inbox", passingAuth), placement("b", "spam", passingAuth),
			}},
			threshold: 0.5, passed: true, fraction: 0.5,
		},
		{
			name:      "threshold 1 never fails on placement",
			pool:      seedtest.PoolReport{Pool: "tx", Seeds: []seedtest.SeedPlacement{placement("a", "missing", nil)}},
			threshold: 1, passed: true, fraction: 1,
		},
		{
			name: "threshold 0 fails on any missing seed",
			pool: seedtest.PoolReport{Pool: "tx", Seeds: []seedtest.SeedPlacement{
				placement("a", "inbox", passingAuth), placement("b", "missing", nil),
			}},
			threshold: 0, fraction: 0.5, failure: "1 of 2 seeds",
		},
		{
			name:      "failed authentication fails whatever the threshold",
			pool:      seedtest.PoolReport{Pool: "tx", Seeds: []seedtest.SeedPlacement{placement("gmail", "inbox", failingAuth)}},
			threshold: 1, failure: "authentication is not pass and aligned (spf=pass dkim=fail dmarc=fail dkim_aligned=false)",
		},
		{
			name:      "a message in spam with failed authentication reports both",
			pool:      seedtest.PoolReport{Pool: "mkt", Seeds: []seedtest.SeedPlacement{placement("gmail", "spam", failingAuth)}},
			threshold: 1, fraction: 1, failure: "pool mkt at gmail",
		},
		{
			name:      "another folder is neither spam nor missing",
			pool:      seedtest.PoolReport{Pool: "mkt", Seeds: []seedtest.SeedPlacement{placement("gmail", "other:Promotions", passingAuth)}},
			threshold: 0, passed: true,
		},
		{
			name:      "a message that was not sent fails",
			pool:      seedtest.PoolReport{Pool: "mkt", SendError: "submission refused the message"},
			threshold: 1, failure: "the message was not sent: submission refused the message",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			report := &seedtest.Report{MaxBadFraction: tc.threshold, Pools: []seedtest.PoolReport{tc.pool}}
			report.Evaluate()
			assert.Equal(t, tc.passed, report.Passed, report.Failures)
			assert.InDelta(t, tc.fraction, report.Pools[0].BadFraction, 1e-9)
			if tc.failure != "" {
				assert.Contains(t, strings.Join(report.Failures, "\n"), tc.failure)
			}
			assert.Equal(t, tc.passed, len(report.Failures) == 0)
		})
	}
}

func TestReportWithoutPoolsFails(t *testing.T) {
	t.Parallel()
	report := &seedtest.Report{MaxBadFraction: 1}
	report.Evaluate()
	assert.False(t, report.Passed)
	assert.Contains(t, report.Failures, "no pool was tested")
}

func TestEvaluateTwiceDoesNotDuplicateFailures(t *testing.T) {
	t.Parallel()
	report := &seedtest.Report{MaxBadFraction: 0, Pools: []seedtest.PoolReport{{Pool: "tx", SendError: "x"}}}
	report.Evaluate()
	report.Evaluate()
	assert.Len(t, report.Failures, 1)
}
