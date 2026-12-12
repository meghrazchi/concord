package ctl_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/ctl"
	"github.com/meghrazchi/concord/internal/mailimport"
	"github.com/meghrazchi/concord/internal/mailimport/imapdriver"
	"github.com/meghrazchi/concord/internal/mailimport/imaptest"
	"github.com/meghrazchi/concord/internal/platform/testnet"
)

const (
	sourcePassword = "canary-source-canary-source"
	destPassword   = "canary-dest-canary-dest"
)

// importRun is the result of one "concordctl mailbox import" run.
type importRun struct {
	code           int
	stdout, stderr string
}

// everything is all the output of the run, where no password may appear.
func (r importRun) everything() string { return r.stdout + r.stderr }

// importEnv is a pair of in-process IMAP servers and the files around them.
type importEnv struct {
	source, destination *imaptest.Server
	core                *fakeScanCore
	statePath           string
}

func newImportEnv(t *testing.T) *importEnv {
	t.Helper()
	return &importEnv{
		source:      imaptest.Start(t, imaptest.Options{Username: "ana@old.example", Password: sourcePassword, Folders: []string{"Sent Items"}}),
		destination: imaptest.Start(t, imaptest.Options{Username: "ana@example.org", Password: destPassword}),
		core:        newFakeScanCore(t),
		statePath:   filepath.Join(t.TempDir(), "state.json"),
	}
}

// seed appends a message to a folder of the source.
func (e *importEnv) seed(t *testing.T, folder, messageID string, flags ...string) {
	t.Helper()
	e.seedBody(t, folder, messageID, "body", flags...)
}

// seedBody is seed with the text of the message body.
func (e *importEnv) seedBody(t *testing.T, folder, messageID, text string, flags ...string) {
	t.Helper()
	client := imapdriver.New(imapdriver.Config{Address: e.source.Address, Username: "ana@old.example", Password: sourcePassword, AllowPlaintext: true})
	defer func() { _ = client.Close() }()
	body := fmt.Appendf(nil, "From: bo@example.org\r\nSubject: s\r\nMessage-ID: <%s>\r\n\r\n%s", messageID, text)
	require.NoError(t, client.Append(t.Context(), folder, mailimport.AppendMessage{
		Flags: flags, InternalDate: time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC), Body: body,
	}))
}

// destMessages lists what the destination holds in a folder.
func (e *importEnv) destMessages(t *testing.T, folder string) []mailimport.MessageMeta {
	t.Helper()
	client := imapdriver.New(imapdriver.Config{Address: e.destination.Address, Username: "ana@example.org", Password: destPassword, AllowPlaintext: true})
	defer func() { _ = client.Close() }()
	metas, err := client.ListMessages(t.Context(), folder, 0)
	if err != nil {
		return nil // the folder does not exist
	}
	return metas
}

func (e *importEnv) args(extra ...string) []string {
	return append([]string{
		"mailbox", "import",
		"--source-host", e.source.Address, "--source-user", "ana@old.example",
		"--dest-host", e.destination.Address, "--dest-user", "ana@example.org",
		"--state", e.statePath, "--insecure-dev", "--rate", "0", "--core-url", e.core.url,
	}, extra...)
}

func (e *importEnv) env() map[string]string {
	return map[string]string{ctl.EnvImportSourcePassword: sourcePassword, ctl.EnvImportDestPassword: destPassword}
}

func runImportCLI(t *testing.T, env map[string]string, args []string, adjust ...func(*ctl.IO)) importRun {
	t.Helper()
	var out, errOut bytes.Buffer
	sio := ctl.IO{
		Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut,
		LookupEnv:     func(name string) (string, bool) { value, found := env[name]; return value, found },
		ImportBackoff: &mailimport.Backoff{Initial: time.Millisecond, Max: time.Millisecond, Attempts: 1},
	}
	for _, change := range adjust {
		change(&sio)
	}
	code := ctl.RunIO(t.Context(), args, sio)
	return importRun{code: code, stdout: out.String(), stderr: errOut.String()}
}

func TestMailboxImportCopiesAMailbox(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	env.seed(t, "INBOX", "a@old", `\Seen`, `\Flagged`)
	env.seed(t, "INBOX", "b@old")
	env.seed(t, "Sent Items", "c@old", `\Answered`)

	result := runImportCLI(t, env.env(), env.args())

	require.Equal(t, ctl.ExitOK, result.code, result.everything())
	assert.Contains(t, result.stdout, "Total: 3 copied")
	inbox := env.destMessages(t, "INBOX")
	require.Len(t, inbox, 2)
	assert.ElementsMatch(t, []string{`\Seen`, `\Flagged`}, inbox[0].Flags)
	assert.True(t, inbox[0].InternalDate.Equal(time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)))
	sent := env.destMessages(t, "Sent")
	require.Len(t, sent, 1, "Sent Items is mapped to the Sent folder by name")
	assert.Contains(t, sent[0].Flags, `\Answered`)

	info, err := os.Stat(env.statePath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestMailboxImportNeverPrintsPasswords(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	env.seed(t, "INBOX", "a@old")

	tests := map[string]importRun{
		"success": runImportCLI(t, env.env(), env.args()),
		"dry run": runImportCLI(t, env.env(), env.args("--dry-run")),
		"wrong source password": runImportCLI(t,
			map[string]string{ctl.EnvImportSourcePassword: "wrong-src-0000", ctl.EnvImportDestPassword: destPassword}, env.args()),
		"wrong destination password": runImportCLI(t,
			map[string]string{ctl.EnvImportSourcePassword: sourcePassword, ctl.EnvImportDestPassword: "wrong-dst-0000"}, env.args()),
		"dead destination": runImportCLI(t, env.env(), append(env.args(), "--dest-host", testnet.DeadAddr(t))),
	}
	for name, result := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, secret := range []string{sourcePassword, destPassword, "wrong-src-0000", "wrong-dst-0000"} {
				assert.NotContains(t, result.everything(), secret)
			}
		})
	}
	assert.Equal(t, ctl.ExitError, tests["wrong source password"].code)
	assert.Equal(t, ctl.ExitError, tests["wrong destination password"].code)
	assert.Equal(t, ctl.ExitError, tests["dead destination"].code)
}

func TestMailboxImportResumesWithoutDuplicates(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	env.seed(t, "INBOX", "a@old")
	env.seed(t, "INBOX", "b@old")
	first := runImportCLI(t, env.env(), env.args())
	require.Equal(t, ctl.ExitOK, first.code, first.everything())

	env.seed(t, "INBOX", "c@old") // arrives at the old provider later
	second := runImportCLI(t, env.env(), env.args())

	require.Equal(t, ctl.ExitOK, second.code, second.everything())
	assert.Contains(t, second.stdout, "Total: 1 copied")
	assert.Len(t, env.destMessages(t, "INBOX"), 3)

	restarted := runImportCLI(t, env.env(), env.args("--restart"))
	require.Equal(t, ctl.ExitOK, restarted.code, restarted.everything())
	assert.Len(t, env.destMessages(t, "INBOX"), 6, "--restart forgets progress and copies everything again")
}

func TestMailboxImportDryRun(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	env.seed(t, "INBOX", "a@old")
	env.seed(t, "Sent Items", "b@old")

	// A dry run needs no destination at all.
	result := runImportCLI(t, map[string]string{ctl.EnvImportSourcePassword: sourcePassword}, []string{
		"mailbox", "import", "--dry-run", "--insecure-dev", "--state", env.statePath,
		"--source-host", env.source.Address, "--source-user", "ana@old.example",
	})

	require.Equal(t, ctl.ExitOK, result.code, result.everything())
	assert.Contains(t, result.stdout, "Dry run")
	assert.Contains(t, result.stdout, "INBOX -> INBOX: 1 to copy")
	assert.Contains(t, result.stdout, "Sent Items -> Sent: 1 to copy")
	assert.NoFileExists(t, env.statePath)
	assert.Empty(t, env.destMessages(t, "INBOX"))
}

func TestMailboxImportReportsOversizeMessages(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	env.seed(t, "INBOX", "a@old")

	result := runImportCLI(t, env.env(), env.args("--max-message-bytes", "10"))

	require.Equal(t, ctl.ExitOK, result.code, "a skipped message does not fail the run")
	assert.Contains(t, result.stdout, "too large: UID 1")
	assert.Contains(t, result.stdout, "1 too large")
	assert.Empty(t, env.destMessages(t, "INBOX"))
}

func tlsImportArgs(source, destination *imaptest.Server) []string {
	return []string{
		"mailbox", "import", "--rate", "0",
		"--source-host", source.Address, "--source-user", "ana@old.example",
		"--dest-host", destination.Address, "--dest-user", "ana@example.org",
		"--allow-unscanned", // these tests are about TLS, not the scan
	}
}

func TestMailboxImportOverTLS(t *testing.T) {
	t.Parallel()
	source := imaptest.Start(t, imaptest.Options{Username: "ana@old.example", Password: sourcePassword, TLS: true})
	destination := imaptest.Start(t, imaptest.Options{Username: "ana@example.org", Password: destPassword, TLS: true, ShareCertificate: source})
	client := imapdriver.New(imapdriver.Config{Address: source.Address, Username: "ana@old.example", Password: sourcePassword, TLSConfig: source.ClientTLS})
	defer func() { _ = client.Close() }()
	require.NoError(t, client.Append(t.Context(), "INBOX", mailimport.AppendMessage{Body: []byte("Message-ID: <t@old>\r\n\r\nx")}))
	args := append(tlsImportArgs(source, destination), "--state", filepath.Join(t.TempDir(), "state.json"))

	result := runImportCLI(t, map[string]string{ctl.EnvImportSourcePassword: sourcePassword, ctl.EnvImportDestPassword: destPassword}, args,
		func(sio *ctl.IO) { sio.ImportTLS = source.ClientTLS })

	require.Equal(t, ctl.ExitOK, result.code, result.everything())
	assert.Contains(t, result.stdout, "Total: 1 copied")
	assert.NotContains(t, result.stderr, "plaintext", "no plaintext warning over TLS")
}

func TestMailboxImportRejectsAnUntrustedCertificate(t *testing.T) {
	t.Parallel()
	source := imaptest.Start(t, imaptest.Options{Username: "ana@old.example", Password: sourcePassword, TLS: true})
	destination := imaptest.Start(t, imaptest.Options{Username: "ana@example.org", Password: destPassword, TLS: true})
	args := append(tlsImportArgs(source, destination), "--state", filepath.Join(t.TempDir(), "state.json"))

	// Only the source's CA is trusted, so the destination is refused.
	result := runImportCLI(t, map[string]string{ctl.EnvImportSourcePassword: sourcePassword, ctl.EnvImportDestPassword: destPassword}, args,
		func(sio *ctl.IO) { sio.ImportTLS = source.ClientTLS })

	assert.Equal(t, ctl.ExitError, result.code)
	assert.Contains(t, result.stderr, "TLS handshake")
	assert.NotContains(t, result.everything(), destPassword)
}

func TestMailboxImportRefusesPlaintextWithoutTheDevFlag(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	args := []string{
		"mailbox", "import", "--state", env.statePath, "--rate", "0",
		"--source-host", env.source.Address, "--source-user", "ana@old.example",
		"--dest-host", env.destination.Address, "--dest-user", "ana@example.org",
		"--allow-unscanned",
	}

	result := runImportCLI(t, env.env(), args)

	assert.Equal(t, ctl.ExitError, result.code, "the plaintext test server is refused by the TLS client")
	assert.Contains(t, result.stdout, "Total: 0 copied")
	assert.NotContains(t, result.everything(), sourcePassword)
}

func TestMailboxImportInsecureDevOnlyForLocalhost(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"imap.gmail.com", "192.0.2.10", "mail.example.org:143"} {
		result := runImportCLI(t, map[string]string{ctl.EnvImportSourcePassword: sourcePassword}, []string{
			"mailbox", "import", "--dry-run", "--insecure-dev", "--source-host", host, "--source-user", "a@b.example",
		})
		assert.Equal(t, ctl.ExitUsage, result.code, host)
		assert.Contains(t, result.stderr, "only for localhost")
	}
	for _, host := range []string{"localhost:1", "127.0.0.1:1", "[::1]:1"} {
		result := runImportCLI(t, map[string]string{ctl.EnvImportSourcePassword: sourcePassword}, []string{
			"mailbox", "import", "--dry-run", "--insecure-dev", "--state", filepath.Join(t.TempDir(), "s.json"),
			"--source-host", host, "--source-user", "a@b.example",
		}, func(sio *ctl.IO) {
			sio.ImportBackoff = &mailimport.Backoff{Initial: time.Millisecond, Max: time.Millisecond, Attempts: 1}
		})
		assert.NotEqual(t, ctl.ExitUsage, result.code, "%s is accepted as localhost: %s", host, result.stderr)
		assert.Contains(t, result.stderr, "plaintext IMAP to localhost", "the warning is shown")
	}
}

func TestMailboxImportPasswordSources(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	env.seed(t, "INBOX", "a@old")
	args := func(extra ...string) []string {
		return append([]string{
			"mailbox", "import", "--dry-run", "--insecure-dev", "--state", env.statePath,
			"--source-host", env.source.Address, "--source-user", "ana@old.example",
		}, extra...)
	}

	t.Run("file", func(t *testing.T) {
		t.Parallel()
		file := writeFile(t, "pw", "  "+sourcePassword+"\n")
		result := runImportCLI(t, nil, args("--source-password-file", file))
		assert.Equal(t, ctl.ExitOK, result.code, result.everything())
	})
	t.Run("file wins over environment", func(t *testing.T) {
		t.Parallel()
		file := writeFile(t, "pw", sourcePassword)
		result := runImportCLI(t, map[string]string{ctl.EnvImportSourcePassword: "wrong"}, args("--source-password-file", file))
		assert.Equal(t, ctl.ExitOK, result.code, result.everything())
	})
	t.Run("prompt", func(t *testing.T) {
		t.Parallel()
		var asked string
		result := runImportCLI(t, nil, args(), func(sio *ctl.IO) {
			sio.PromptSecret = func(prompt string) (string, error) { asked = prompt; return sourcePassword, nil }
		})
		assert.Equal(t, ctl.ExitOK, result.code, result.everything())
		assert.Contains(t, asked, "source account ana@old.example")
		assert.NotContains(t, result.everything(), sourcePassword)
	})
	t.Run("prompt failure", func(t *testing.T) {
		t.Parallel()
		result := runImportCLI(t, nil, args(), func(sio *ctl.IO) {
			sio.PromptSecret = func(string) (string, error) { return "", errors.New("no tty") }
		})
		assert.Equal(t, ctl.ExitUsage, result.code)
	})
	t.Run("none available", func(t *testing.T) {
		t.Parallel()
		result := runImportCLI(t, nil, args())
		assert.Equal(t, ctl.ExitUsage, result.code)
		assert.Contains(t, result.stderr, ctl.EnvImportSourcePassword)
	})
	t.Run("file readable by others", func(t *testing.T) {
		t.Parallel()
		file := writeFile(t, "pw", sourcePassword)
		require.NoError(t, os.Chmod(file, 0o644))
		result := runImportCLI(t, nil, args("--source-password-file", file))
		assert.Equal(t, ctl.ExitUsage, result.code)
		assert.Contains(t, result.stderr, "chmod 600")
		assert.NotContains(t, result.everything(), sourcePassword)
	})
	t.Run("empty file", func(t *testing.T) {
		t.Parallel()
		result := runImportCLI(t, nil, args("--source-password-file", writeFile(t, "pw", "\n")))
		assert.Equal(t, ctl.ExitUsage, result.code)
	})
	t.Run("missing file", func(t *testing.T) {
		t.Parallel()
		result := runImportCLI(t, nil, args("--source-password-file", filepath.Join(t.TempDir(), "none")))
		assert.Equal(t, ctl.ExitUsage, result.code)
	})
}

func TestMailboxImportHasNoPasswordFlag(t *testing.T) {
	t.Parallel()
	result := runImportCLI(t, nil, []string{"mailbox", "import", "--source-password", "x", "--source-host", "h", "--source-user", "u"})
	assert.Equal(t, ctl.ExitUsage, result.code)
	_, _, usage := run(t, "mailbox", "import", "-h")
	assert.NotContains(t, usage, "--source-password ", "only the -file variant exists")
	assert.Contains(t, usage, "source-password-file")
}

func TestMailboxImportUsageErrors(t *testing.T) {
	t.Parallel()
	tests := map[string][]string{
		"no flags":             {"mailbox", "import"},
		"source user missing":  {"mailbox", "import", "--source-host", "h"},
		"destination missing":  {"mailbox", "import", "--source-host", "h", "--source-user", "u"},
		"bad gmail mode":       {"mailbox", "import", "--dry-run", "--source-host", "h", "--source-user", "u", "--gmail-labels", "all"},
		"negative rate":        {"mailbox", "import", "--dry-run", "--source-host", "h", "--source-user", "u", "--rate", "-1"},
		"zero size cap":        {"mailbox", "import", "--dry-run", "--source-host", "h", "--source-user", "u", "--max-message-bytes", "0"},
		"extra argument":       {"mailbox", "import", "--dry-run", "--source-host", "h", "--source-user", "u", "extra"},
		"empty host":           {"mailbox", "import", "--dry-run", "--source-host", " ", "--source-user", "u"},
		"host with path":       {"mailbox", "import", "--dry-run", "--source-host", "h/x", "--source-user", "u"},
		"host without name":    {"mailbox", "import", "--dry-run", "--source-host", ":993", "--source-user", "u"},
		"unknown flag":         {"mailbox", "import", "--bogus"},
		"unknown subcommand":   {"mailbox", "export"},
		"no subcommand":        {"mailbox"},
		"destination bad host": {"mailbox", "import", "--source-host", "h", "--source-user", "u", "--dest-host", "a/b", "--dest-user", "d"},
	}
	for name, args := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result := runImportCLI(t, map[string]string{
				ctl.EnvImportSourcePassword: sourcePassword, ctl.EnvImportDestPassword: destPassword,
			}, args)
			assert.Equal(t, ctl.ExitUsage, result.code, result.everything())
		})
	}
}

func TestMailboxHelp(t *testing.T) {
	t.Parallel()
	code, out, _ := run(t, "mailbox", "help")
	assert.Equal(t, ctl.ExitOK, code)
	assert.Contains(t, out, "import")
	code, _, errOut := run(t, "mailbox", "import", "--help")
	assert.Equal(t, ctl.ExitOK, code)
	assert.Contains(t, errOut, "inbound spam checks")
	_, out, _ = run(t, "help")
	assert.Contains(t, out, "mailbox")
}

func TestMailboxImportBadStateFile(t *testing.T) {
	t.Parallel()
	env := newImportEnv(t)
	require.NoError(t, os.WriteFile(env.statePath, []byte("{broken"), 0o600))
	result := runImportCLI(t, env.env(), env.args())
	assert.Equal(t, ctl.ExitError, result.code)
	assert.Contains(t, result.stderr, "import state")
}
