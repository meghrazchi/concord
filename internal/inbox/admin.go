package inbox

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/inbox/mailread"
	"github.com/meghrazchi/concord/internal/inbox/mailread/jmap"
	"github.com/meghrazchi/concord/internal/inbox/reindex"
	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/service"
	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/backend"
)

// Operator commands of concord-inbox (docs/INBOX.md section 7), run as
// `concord-inbox <command>` in an inbox pod or a one-off job with the
// service's environment. They live here rather than in concordctl because
// they need what only concord-inbox holds: the search index key, the mail
// server's credentials and the inbox service token.
//
//	concord-inbox reindex --org org_x [--mailbox mbx_y] [--after mbx_z] [--replace] [--rate n]
//	concord-inbox search-erase --org org_x [--mailbox mbx_y]
const adminUsage = `Usage: concord-inbox <command> [flags]

Commands:
  reindex       Rebuild the search index of an organization or a mailbox from stored mail
  search-erase  Remove an organization's or a mailbox's documents from the search index

Run a command with -h for its flags.
`

// Exit codes of the operator commands.
const (
	AdminExitOK      = 0
	AdminExitFailed  = 1
	AdminExitUsage   = 2
	AdminExitNoIndex = 3
)

// IsAdminCommand reports whether the first argument names an operator
// command rather than the service.
func IsAdminCommand(args []string) bool {
	return len(args) > 0 && (args[0] == "reindex" || args[0] == "search-erase" || args[0] == "help")
}

// eraseAttempts and eraseBackoff govern search-erase: an erase that fails is
// retried a few times before the command exits non-zero for its scheduler
// to run it again.
const (
	defaultEraseAttempts = 5
	eraseBackoff         = 2 * time.Second
)

// Admin is what the operator commands run against.
type Admin struct {
	// Index is the search backend; nil when search is off.
	Index search.MailIndex
	// Directory lists the shard's domains and mailboxes.
	Directory reindex.Directory
	// Reader reads the stored mail (reindex only; nil when not configured).
	Reader mailread.Reader
	// Shard is the shard to rebuild.
	Shard string
	// Stdout and Stderr receive the command's output.
	Stdout, Stderr io.Writer
	// Wait waits between erase attempts (default a timer).
	Wait func(ctx context.Context, d time.Duration) error
}

// RunAdmin loads the configuration from the environment (environ replaces
// the process environment when non-nil), builds what the command needs and
// runs it. The process runs the reconcile role's settings: the inbox token,
// the search keys and the mail server's address, and none of the hook's.
func RunAdmin(ctx context.Context, args []string, environ map[string]string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" {
		return writeUsage(stdout, AdminExitOK)
	}
	if environ == nil {
		environ = map[string]string{}
		for _, kv := range os.Environ() {
			if key, value, ok := strings.Cut(kv, "="); ok {
				environ[key] = value
			}
		}
	}
	environ[config.Prefix+"INBOX_ROLE"] = RoleReconcile
	var cfg Config
	program := service.Program{Name: ServiceName, Stderr: stderr}
	loadOptions := []config.Option{config.WithEnvironment(environ), config.WithDefaults(map[string]string{"SERVICE_NAME": ServiceName})}
	if err := config.Load(&cfg, loadOptions...); err != nil {
		return service.ReportConfigError(program, err)
	}
	admin := Admin{Shard: cfg.Shard, Stdout: stdout, Stderr: stderr}
	if cfg.Search.Enabled() {
		index, err := backend.Open(cfg.Search, backend.Options{Env: cfg.Env})
		if err != nil {
			return failf(stderr, "inbox: search: %v", err)
		}
		admin.Index = index
	}
	admin.Directory = NewClients(&cfg).Sync
	if args[0] == "reindex" && admin.Index != nil {
		reader, err := jmap.New(jmap.Config{URL: cfg.StalwartURL, MasterUser: cfg.StalwartMasterUser, MasterSecret: cfg.StalwartMasterSecret})
		if err != nil {
			return failf(stderr, "inbox: CONCORD_STALWART_MASTER_USER and CONCORD_STALWART_MASTER_SECRET are required to read stored mail: %v", err)
		}
		admin.Reader = reader
	}
	return admin.Run(ctx, args)
}

// Run runs one operator command.
func (a *Admin) Run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		return writeUsage(a.Stderr, AdminExitUsage)
	}
	switch args[0] {
	case "reindex":
		return a.reindex(ctx, args[1:])
	case "search-erase":
		return a.eraseSearch(ctx, args[1:])
	case "help", "-h", "-help", "--help":
		return writeUsage(a.Stdout, AdminExitOK)
	default:
		_, _ = fmt.Fprintf(a.Stderr, "concord-inbox: unknown command %q\n\n", args[0])
		return writeUsage(a.Stderr, AdminExitUsage)
	}
}

func writeUsage(w io.Writer, code int) int {
	if _, err := io.WriteString(w, adminUsage); err != nil {
		return AdminExitFailed
	}
	return code
}

func failf(w io.Writer, format string, args ...any) int {
	_, _ = fmt.Fprintf(w, "concord-inbox: "+format+"\n", args...)
	return AdminExitFailed
}

// reindex rebuilds an organization's or a mailbox's index.
func (a *Admin) reindex(ctx context.Context, args []string) int {
	flags := flag.NewFlagSet("reindex", flag.ContinueOnError)
	flags.SetOutput(a.Stderr)
	scope := reindex.Scope{}
	flags.StringVar(&scope.OrgID, "org", "", "organization ID to rebuild (required)")
	flags.StringVar(&scope.MailboxID, "mailbox", "", "rebuild only this mailbox of the organization")
	flags.StringVar(&scope.After, "after", "", "resume: skip the mailboxes up to and including this ID (the last one reported done)")
	flags.BoolVar(&scope.Replace, "replace", false, "erase each mailbox's documents before rebuilding it")
	rate := flags.Int("rate", reindex.DefaultPerSecond, "most messages read per second")
	batch := flags.Int("batch", reindex.DefaultBatchSize, "messages read and written at once")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return AdminExitOK
		}
		return AdminExitUsage
	}
	if a.Index == nil {
		_, _ = fmt.Fprintln(a.Stderr, "concord-inbox: "+reindex.ErrSearchOff.Error())
		return AdminExitNoIndex
	}
	if a.Reader == nil {
		return failf(a.Stderr, "no mail reader is configured")
	}
	reindexer, err := reindex.New(reindex.Options{
		Directory: a.Directory, Reader: a.Reader, Index: a.Index, Shard: a.Shard, BatchSize: *batch, PerSecond: *rate,
		Logger: slog.New(slog.NewTextHandler(a.Stderr, nil)),
	})
	if err != nil {
		return failf(a.Stderr, "%v", err)
	}
	report, err := reindexer.Run(ctx, scope)
	_, _ = fmt.Fprintf(a.Stdout, "reindexed %d mailboxes, %d messages; last mailbox done: %s\n", report.Mailboxes, report.Messages, orNone(report.LastDone))
	if len(report.Failed) > 0 {
		_, _ = fmt.Fprintf(a.Stdout, "failed mailboxes (run again with --mailbox): %s\n", strings.Join(report.Failed, ", "))
	}
	switch {
	case err != nil:
		return failf(a.Stderr, "%v (resume with --after %s)", err, orNone(report.LastDone))
	case len(report.Failed) > 0:
		return AdminExitFailed
	}
	return AdminExitOK
}

func orNone(id string) string {
	if id == "" {
		return "none"
	}
	return id
}

// eraseSearch removes an organization's or a mailbox's documents from the
// index. It is idempotent, and retried on failure; with search off there is
// nothing to erase, which succeeds.
func (a *Admin) eraseSearch(ctx context.Context, args []string) int {
	flags := flag.NewFlagSet("search-erase", flag.ContinueOnError)
	flags.SetOutput(a.Stderr)
	orgID := flags.String("org", "", "organization ID (required)")
	mailboxID := flags.String("mailbox", "", "erase only this mailbox of the organization")
	attempts := flags.Int("attempts", defaultEraseAttempts, "tries before giving up")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return AdminExitOK
		}
		return AdminExitUsage
	}
	if *orgID == "" || !search.ValidID(*orgID) || (*mailboxID != "" && !search.ValidID(*mailboxID)) {
		_, _ = fmt.Fprintln(a.Stderr, "concord-inbox: name the organization to erase (--org), and optionally one of its mailboxes")
		return AdminExitUsage
	}
	if a.Index == nil {
		_, _ = fmt.Fprintln(a.Stdout, "search is turned off (CONCORD_SEARCH_DRIVER=none): nothing to erase")
		return AdminExitOK
	}
	erase := func() error { return a.Index.EraseOrg(ctx, *orgID) }
	if *mailboxID != "" {
		erase = func() error { return a.Index.EraseMailbox(ctx, *orgID, *mailboxID) }
	}
	wait := a.Wait
	if wait == nil {
		wait = sleepContext
	}
	var err error
	delay := eraseBackoff
	for attempt := 1; attempt <= max(*attempts, 1); attempt++ {
		if err = erase(); err == nil {
			_, _ = fmt.Fprintln(a.Stdout, "erased")
			return AdminExitOK
		}
		_, _ = fmt.Fprintf(a.Stderr, "concord-inbox: erase attempt %d failed: %s\n", attempt, search.Outcome(err))
		if attempt == max(*attempts, 1) || wait(ctx, delay) != nil {
			break
		}
		delay *= 2
	}
	return failf(a.Stderr, "the erase did not succeed; run it again")
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return fmt.Errorf("wait: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}
