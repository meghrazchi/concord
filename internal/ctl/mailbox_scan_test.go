package ctl_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/ctl"
	"github.com/meghrazchi/concord/internal/mailimport"
	"github.com/meghrazchi/concord/internal/platform/authn"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/platform/testnet"
)

// eicarTestString is the standard antivirus test file; it is harmless.
const eicarTestString = `X5O!P%@AP[4\PZX54(P^)7CC)7}$EICAR-STANDARD-ANTIVIRUS-TEST-FILE!$H+H*`

const eicarSignature = "Eicar-Test-Signature"

// fakeScanCore is an in-process MailScanService that, like the real one,
// accepts only the destination mailbox's app password and reports the EICAR
// test string as infected.
type fakeScanCore struct {
	corev1connect.UnimplementedMailScanServiceHandler
	url string

	mu sync.Mutex
	// scans is the number of messages scanned.
	scans int
	// largest is the size of the biggest message received.
	largest int
	// password is the app password the core accepts.
	password string
	// unavailable makes the scanner answer SCAN_VERDICT_UNAVAILABLE.
	unavailable bool
	// rateLimitFirst makes the first call answer RATE_LIMITED.
	rateLimitFirst bool
}

func newFakeScanCore(t *testing.T) *fakeScanCore {
	t.Helper()
	core := &fakeScanCore{password: destPassword}
	mux := http.NewServeMux()
	mux.Handle(corev1connect.NewMailScanServiceHandler(core))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	core.url = server.URL
	return core
}

func (c *fakeScanCore) ScanMessage(_ context.Context, stream *connect.ClientStream[corev1.ScanMessageRequest]) (*connect.Response[corev1.ScanMessageResponse], error) {
	want := "Bearer " + authn.MailboxBearer("ana@example.org", c.password)
	if stream.RequestHeader().Get(authn.AuthorizationHeader) != want {
		return nil, connect.NewError(connect.CodeUnauthenticated, nil)
	}
	var message []byte
	for stream.Receive() {
		message = append(message, stream.Msg().GetChunk()...)
	}
	if err := stream.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rateLimitFirst {
		c.rateLimitFirst = false
		return nil, reason.NewError(reason.RateLimited, "too many scans", map[string]string{"retry_after": "1"})
	}
	c.scans++
	c.largest = max(c.largest, len(message))
	response := &corev1.ScanMessageResponse{Verdict: corev1.ScanVerdict_SCAN_VERDICT_CLEAN}
	switch {
	case c.unavailable:
		response.Verdict = corev1.ScanVerdict_SCAN_VERDICT_UNAVAILABLE
	case bytes.Contains(message, []byte(eicarTestString)):
		response.Verdict, response.Signature = corev1.ScanVerdict_SCAN_VERDICT_INFECTED, eicarSignature
	}
	return connect.NewResponse(response), nil
}

func (c *fakeScanCore) scanCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.scans
}

// seedInfected appends a message that is the EICAR test file.
func (e *importEnv) seedInfected(t *testing.T) {
	t.Helper()
	e.seedBody(t, "INBOX", "virus@old", eicarTestString)
}

func TestMailboxImportSkipsInfectedMessagesAndReportsThem(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	env.seed(t, "INBOX", "clean@old")
	env.seedInfected(t)
	env.seed(t, "INBOX", "after@old")

	result := runImportCLI(t, env.env(), env.args())

	require.Equal(t, ctl.ExitOK, result.code, result.everything())
	assert.Len(t, env.destMessages(t, "INBOX"), 2, "the infected message is never appended")
	assert.Contains(t, result.stdout, "INFECTED, not copied: UID 2 (Eicar-Test-Signature)")
	assert.Contains(t, result.stdout, "1 infected (not copied)")
	assert.Equal(t, 3, env.core.scanCount())

	var state struct {
		Folders []struct {
			Folder   string `json:"folder"`
			LastUID  uint32 `json:"last_uid"`
			Infected []struct {
				UID       uint32 `json:"uid"`
				Signature string `json:"signature"`
			} `json:"infected"`
		} `json:"folders"`
	}
	data, err := os.ReadFile(env.statePath)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &state))
	require.NotEmpty(t, state.Folders)
	inbox := state.Folders[0]
	require.Equal(t, "INBOX", inbox.Folder)
	assert.Equal(t, uint32(3), inbox.LastUID)
	require.Len(t, inbox.Infected, 1)
	assert.Equal(t, uint32(2), inbox.Infected[0].UID)
	assert.Equal(t, eicarSignature, inbox.Infected[0].Signature)
	assert.NotContains(t, string(data), eicarTestString, "no message content in the state")
}

func TestMailboxImportResumesAfterASkippedMessage(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	env.seedInfected(t)
	env.seed(t, "INBOX", "a@old")
	first := runImportCLI(t, env.env(), env.args())
	require.Equal(t, ctl.ExitOK, first.code, first.everything())

	env.seed(t, "INBOX", "b@old")
	second := runImportCLI(t, env.env(), env.args())

	require.Equal(t, ctl.ExitOK, second.code, second.everything())
	assert.Contains(t, second.stdout, "Total: 1 copied")
	assert.Equal(t, 3, env.core.scanCount(), "the infected message is not scanned again")
	assert.Len(t, env.destMessages(t, "INBOX"), 2)
}

func TestMailboxImportStopsWhenTheScanIsUnavailable(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	env.seed(t, "INBOX", "a@old")
	env.core.unavailable = true

	result := runImportCLI(t, env.env(), env.args())

	assert.Equal(t, ctl.ExitError, result.code)
	assert.Contains(t, result.stderr, "virus scan unavailable")
	assert.Contains(t, result.stderr, "--allow-unscanned")
	assert.Empty(t, env.destMessages(t, "INBOX"), "nothing unscanned is copied")

	env.core.unavailable = false
	again := runImportCLI(t, env.env(), env.args())
	require.Equal(t, ctl.ExitOK, again.code, again.everything())
	assert.Len(t, env.destMessages(t, "INBOX"), 1, "the same state continues once the scan works")
}

func TestMailboxImportAllowUnscannedCopiesLoudly(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	env.seed(t, "INBOX", "a@old")
	env.core.unavailable = true

	result := runImportCLI(t, env.env(), env.args("--allow-unscanned"))

	require.Equal(t, ctl.ExitOK, result.code, result.everything())
	assert.Len(t, env.destMessages(t, "INBOX"), 1)
	assert.Contains(t, result.stdout, "UNSCANNED, copied anyway: UID 1")
	assert.Contains(t, result.stdout, "WARNING: 1 messages were copied WITHOUT a malware scan")
}

func TestMailboxImportAllowUnscannedStillSkipsInfectedMessages(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	env.seedInfected(t)

	result := runImportCLI(t, env.env(), env.args("--allow-unscanned"))

	require.Equal(t, ctl.ExitOK, result.code, result.everything())
	assert.Empty(t, env.destMessages(t, "INBOX"))
	assert.Contains(t, result.stdout, "INFECTED, not copied")
}

func TestMailboxImportWithoutACoreIsAUsageError(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	args := env.args()
	for index, arg := range args {
		if arg == "--core-url" {
			args = append(args[:index], args[index+2:]...)
			break
		}
	}

	result := runImportCLI(t, env.env(), args)

	assert.Equal(t, ctl.ExitUsage, result.code)
	assert.Contains(t, result.stderr, "--allow-unscanned")
}

func TestMailboxImportCoreURLFromTheEnvironment(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	env.seed(t, "INBOX", "a@old")
	args := env.args()
	for index, arg := range args {
		if arg == "--core-url" {
			args = append(args[:index], args[index+2:]...)
			break
		}
	}
	vars := env.env()
	vars[ctl.EnvCoreURL] = env.core.url

	result := runImportCLI(t, vars, args)

	require.Equal(t, ctl.ExitOK, result.code, result.everything())
	assert.Equal(t, 1, env.core.scanCount())
}

func TestMailboxImportRefusesPlaintextCoreWithoutTheDevFlag(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	args := []string{
		"mailbox", "import", "--state", env.statePath, "--rate", "0", "--core-url", env.core.url,
		"--source-host", env.source.Address, "--source-user", "ana@old.example",
		"--dest-host", env.destination.Address, "--dest-user", "ana@example.org",
	}

	result := runImportCLI(t, env.env(), args)

	assert.Equal(t, ctl.ExitUsage, result.code)
	assert.Contains(t, result.stderr, "must be https")
	assert.NotContains(t, result.everything(), destPassword)
}

func TestMailboxImportRejectsABadCoreURL(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	for _, bad := range []string{"not a url", "ftp://core.example", "https://user:pw@core.example", "https://"} {
		result := runImportCLI(t, env.env(), env.args("--core-url", bad))
		assert.Equal(t, ctl.ExitUsage, result.code, bad)
	}
}

func TestMailboxImportFailsClosedWhenTheCoreIsUnreachable(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	env.seed(t, "INBOX", "a@old")

	result := runImportCLI(t, env.env(), env.args("--core-url", "http://"+testnet.DeadAddr(t)))

	assert.Equal(t, ctl.ExitError, result.code)
	assert.Contains(t, result.stderr, "virus scan unavailable")
	assert.Empty(t, env.destMessages(t, "INBOX"))
	assert.NotContains(t, result.everything(), destPassword)
}

func TestMailboxImportFailsClosedWhenTheCoreRefusesThePassword(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	env.seed(t, "INBOX", "a@old")
	env.core.password = "another-app-password-0000" // the IMAP server still accepts destPassword

	result := runImportCLI(t, env.env(), env.args())

	assert.Equal(t, ctl.ExitError, result.code)
	assert.Contains(t, result.stderr, "refused the mailbox app password")
	assert.Empty(t, env.destMessages(t, "INBOX"))
}

func TestMailboxImportRetriesAScanThatIsRateLimited(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	env.seed(t, "INBOX", "a@old")
	env.core.rateLimitFirst = true

	result := runImportCLI(t, env.env(), env.args(), func(sio *ctl.IO) {
		sio.ImportBackoff = &mailimport.Backoff{Initial: time.Millisecond, Max: time.Millisecond, Attempts: 3}
	})

	require.Equal(t, ctl.ExitOK, result.code, result.everything())
	assert.Len(t, env.destMessages(t, "INBOX"), 1)
}

func TestMailboxImportSendsLargeMessagesInChunks(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	env.seedBody(t, "INBOX", "big@old", string(bytes.Repeat([]byte("x"), 2500000)))

	result := runImportCLI(t, env.env(), env.args())

	require.Equal(t, ctl.ExitOK, result.code, result.everything())
	assert.Greater(t, env.core.largest, 2500000, "the whole message reached the core in several frames")
	assert.Len(t, env.destMessages(t, "INBOX"), 1)
}

func TestMailboxImportDryRunNeedsNoCoreAndDoesNotScan(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	env.seedInfected(t)

	result := runImportCLI(t, map[string]string{ctl.EnvImportSourcePassword: sourcePassword}, []string{
		"mailbox", "import", "--dry-run", "--insecure-dev", "--state", env.statePath,
		"--source-host", env.source.Address, "--source-user", "ana@old.example",
	})

	require.Equal(t, ctl.ExitOK, result.code, result.everything())
	assert.Contains(t, result.stdout, "each message copied is scanned for malware first")
	assert.Zero(t, env.core.scanCount())
}
