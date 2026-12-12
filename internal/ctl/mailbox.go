package ctl

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/term"

	"github.com/meghrazchi/concord/internal/mailimport"
	"github.com/meghrazchi/concord/internal/mailimport/imapdriver"
)

// Environment variables that carry the two passwords of "mailbox import".
// Passwords are never taken from the command line, where they would show up
// in the process list and the shell history.
const (
	EnvImportSourcePassword = "CONCORD_IMPORT_SOURCE_PASSWORD"
	EnvImportDestPassword   = "CONCORD_IMPORT_DEST_PASSWORD"
)

const (
	defaultIMAPPort    = "993"
	stateFileName      = "mailbox-import-state.json"
	passwordFileMaxBit = 0o077
)

const mailboxUsage = `Usage: concordctl mailbox <command> [flags]

Commands:
  import  Copy a mailbox from another IMAP server into a Concord mailbox
`

const mailboxImportUsage = `Usage: concordctl mailbox import [flags]

Copies every folder of a source mailbox (Google Workspace, Microsoft 365 or
any IMAP server) into a Concord mailbox over IMAP, keeping flags (\Seen,
\Flagged, \Answered, \Draft) and the received date. Special folders (Sent,
Drafts, Trash, Junk, Archive) are matched by SPECIAL-USE, then by name.

Both servers are reached over TLS (port 993 unless given).

Passwords are never read from the command line. For each of the two
accounts, in this order: a file (--source-password-file, --dest-password-file;
must be readable by you only), the environment (CONCORD_IMPORT_SOURCE_PASSWORD,
CONCORD_IMPORT_DEST_PASSWORD), or a prompt when stdin is a terminal. The
destination password is a mailbox app password. A dry run needs only the
source.

The import can be interrupted and repeated: progress is saved per source
host, user and folder in the state file, and a repeated run continues after
the last copied message. If the source renumbers a folder (UIDVALIDITY), the
folder restarts and each message is checked against the destination by
Message-ID, so nothing is duplicated.

Imported mail is appended directly to the mailbox, so it does not pass the
inbound spam checks. Every message is first scanned for malware by the Mail
Core (--core-url or CONCORD_CORE_URL, authenticated with the destination
mailbox app password, and CONCORD_WORKLOAD_TOKEN_FILE when the core
enforces workload identity: see "concordctl admin"). An infected message is not copied and is listed in
the report. If the scan cannot answer, the import stops before copying the
message; --allow-unscanned copies such messages anyway and lists them.

Flags:
`

// mailboxImportFlags are the parsed flags of "mailbox import".
type mailboxImportFlags struct {
	sourceHost, sourceUser, sourcePasswordFile string
	destHost, destUser, destPasswordFile       string
	coreURL                                    string
	statePath                                  string
	gmailLabels                                string
	rate                                       float64
	maxBytesPerSecond                          int64
	maxMessageBytes                            int64
	dryRun, restart, insecureDev               bool
	allowUnscanned                             bool
}

func runMailbox(ctx context.Context, args []string, sio IO) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		code := ExitUsage
		out := sio.Stderr
		if len(args) > 0 {
			code, out = ExitOK, sio.Stdout
		}
		printText(out, mailboxUsage)
		return code
	}
	if args[0] != "import" {
		printText(sio.Stderr, fmt.Sprintf("concordctl mailbox: unknown command %q\n\n%s", args[0], mailboxUsage))
		return ExitUsage
	}
	return runMailboxImport(ctx, args[1:], sio)
}

func runMailboxImport(ctx context.Context, args []string, sio IO) int {
	flags := flag.NewFlagSet("import", flag.ContinueOnError)
	var opts mailboxImportFlags
	registerImportFlags(flags, &opts)
	flags.Usage = func() {
		printText(sio.Stderr, mailboxImportUsage)
		flags.PrintDefaults()
	}
	flags.SetOutput(sio.Stderr)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if flags.NArg() > 0 {
		return importUsageError(sio, fmt.Sprintf("unexpected argument %q", flags.Arg(0)))
	}
	setup, err := buildImportSetup(&opts, sio)
	if err != nil {
		return importUsageError(sio, err.Error())
	}
	return runImport(ctx, setup, sio)
}

func registerImportFlags(flags *flag.FlagSet, opts *mailboxImportFlags) {
	flags.StringVar(&opts.sourceHost, "source-host", "", "source IMAP server, host or host:port (required)")
	flags.StringVar(&opts.sourceUser, "source-user", "", "source account user name (required)")
	flags.StringVar(&opts.sourcePasswordFile, "source-password-file", "", "file holding the source password (mode 0600)")
	flags.StringVar(&opts.destHost, "dest-host", "", "Concord IMAP server, host or host:port (required unless --dry-run)")
	flags.StringVar(&opts.destUser, "dest-user", "", "Concord mailbox address (required unless --dry-run)")
	flags.StringVar(&opts.destPasswordFile, "dest-password-file", "", "file holding the mailbox app password (mode 0600)")
	flags.StringVar(&opts.coreURL, "core-url", "", "Mail Core URL that scans mail for malware (default: "+EnvCoreURL+")")
	flags.BoolVar(&opts.allowUnscanned, "allow-unscanned", false, "copy messages the malware scan could not check (listed in the report)")
	flags.StringVar(&opts.statePath, "state", "", "resume state file (default: <user config dir>/concord/"+stateFileName+")")
	flags.StringVar(&opts.gmailLabels, "gmail-labels", string(mailimport.GmailLabelsPrimary),
		"Gmail messages with several labels: primary (import once) or copy (once per label folder)")
	flags.Float64Var(&opts.rate, "rate", defaultImportRate, "messages per second (0 = unlimited)")
	flags.Int64Var(&opts.maxBytesPerSecond, "max-bytes-per-sec", 0, "bytes per second (0 = unlimited)")
	flags.Int64Var(&opts.maxMessageBytes, "max-message-bytes", mailimport.DefaultMaxMessageBytes, "skip messages larger than this")
	flags.BoolVar(&opts.dryRun, "dry-run", false, "list folders and message counts; copy nothing")
	flags.BoolVar(&opts.restart, "restart", false, "forget saved progress for this source and start over")
	flags.BoolVar(&opts.insecureDev, "insecure-dev", false, "plaintext IMAP, accepted only for localhost (development)")
}

// defaultImportRate is gentle enough for Google and Microsoft limits.
const defaultImportRate = 5

// importSetup is everything resolved from the flags.
type importSetup struct {
	source, destination imapdriver.Config
	sourceKey           mailimport.SourceKey
	statePath           string
	options             mailimport.Options
	restart             bool
	// coreURL is the Mail Core that scans mail; empty only with
	// --allow-unscanned or --dry-run.
	coreURL string
}

func importUsageError(sio IO, message string) int {
	printText(sio.Stderr, "concordctl mailbox import: "+message+"\n")
	return ExitUsage
}

// buildImportSetup validates the flags and reads the passwords.
func buildImportSetup(opts *mailboxImportFlags, sio IO) (importSetup, error) {
	var setup importSetup
	labels, err := validateImportFlags(opts)
	if err != nil {
		return setup, err
	}
	var sourceHost string
	if setup.source, sourceHost, err = importAccount("source", opts.sourceHost, opts.sourceUser, opts.insecureDev); err != nil {
		return setup, err
	}
	if setup.source.Password, err = readImportPassword(sio, "source", opts.sourceUser, EnvImportSourcePassword, opts.sourcePasswordFile); err != nil {
		return setup, err
	}
	if !opts.dryRun {
		if setup.destination, _, err = importAccount("destination", opts.destHost, opts.destUser, opts.insecureDev); err != nil {
			return setup, err
		}
		if setup.destination.Password, err = readImportPassword(sio, "destination", opts.destUser, EnvImportDestPassword, opts.destPasswordFile); err != nil {
			return setup, err
		}
	}
	if !opts.dryRun {
		if setup.coreURL, err = importCoreURL(opts, sio); err != nil {
			return setup, err
		}
	}
	if setup.statePath, err = importStatePath(opts.statePath); err != nil {
		return setup, err
	}
	setup.sourceKey = mailimport.SourceKey{Host: strings.ToLower(sourceHost), User: opts.sourceUser}
	setup.restart = opts.restart
	setup.options = mailimport.Options{
		Source:            setup.sourceKey,
		MaxMessageBytes:   opts.maxMessageBytes,
		MessagesPerSecond: opts.rate,
		BytesPerSecond:    opts.maxBytesPerSecond,
		GmailLabels:       labels,
		DryRun:            opts.dryRun,
		AllowUnscanned:    opts.allowUnscanned,
		Progress:          sio.Stderr,
	}
	if sio.ImportBackoff != nil {
		setup.options.Backoff = *sio.ImportBackoff
	}
	return setup, nil
}

// validateImportFlags checks the flags that need no I/O.
func validateImportFlags(opts *mailboxImportFlags) (mailimport.GmailLabels, error) {
	if opts.sourceHost == "" || opts.sourceUser == "" {
		return "", errors.New("give --source-host and --source-user")
	}
	if !opts.dryRun && (opts.destHost == "" || opts.destUser == "") {
		return "", errors.New("give --dest-host and --dest-user (or --dry-run)")
	}
	labels := mailimport.GmailLabels(opts.gmailLabels)
	if labels != mailimport.GmailLabelsPrimary && labels != mailimport.GmailLabelsCopy {
		return "", fmt.Errorf("--gmail-labels must be %q or %q", mailimport.GmailLabelsPrimary, mailimport.GmailLabelsCopy)
	}
	if opts.rate < 0 || opts.maxBytesPerSecond < 0 || opts.maxMessageBytes <= 0 {
		return "", errors.New("--rate and --max-bytes-per-sec must not be negative and --max-message-bytes must be positive")
	}
	return labels, nil
}

// importCoreURL resolves the Mail Core that scans the mail: --core-url, then
// CONCORD_CORE_URL. Without one, the import runs only with --allow-unscanned.
// The mailbox app password goes to the core, so the URL must be https;
// --insecure-dev allows plaintext to localhost only, like the IMAP sessions.
func importCoreURL(opts *mailboxImportFlags, sio IO) (string, error) {
	raw := strings.TrimSpace(opts.coreURL)
	if raw == "" {
		raw = lookupEnv(sio, EnvCoreURL)
	}
	if raw == "" {
		if opts.allowUnscanned {
			return "", nil
		}
		return "", errors.New("give --core-url (or set " + EnvCoreURL + ") so the Mail Core can scan the mail for malware, or --allow-unscanned to copy it unscanned")
	}
	base, err := parseCoreURL(raw)
	if err != nil {
		return "", fmt.Errorf("--core-url (or %s) %w", EnvCoreURL, err)
	}
	parsed, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("--core-url: %w", err)
	}
	if parsed.Scheme == "http" && (!opts.insecureDev || !isLoopbackHost(parsed.Hostname())) {
		return "", errors.New("--core-url must be https (the mailbox app password is sent to it); --insecure-dev allows http to localhost only")
	}
	return base, nil
}

// importAccount builds the connection settings of one side and returns its
// host name. TLS is the only way in; --insecure-dev opens plaintext, and only
// to localhost.
func importAccount(role, hostFlag, user string, insecureDev bool) (config imapdriver.Config, host string, err error) {
	address, host, err := imapAddress(hostFlag)
	if err != nil {
		return imapdriver.Config{}, "", fmt.Errorf("--%s host: %w", role, err)
	}
	config = imapdriver.Config{Address: address, Username: user}
	if insecureDev {
		if !isLoopbackHost(host) {
			return config, host, fmt.Errorf("--insecure-dev allows plaintext only for localhost, not %q", host)
		}
		config.AllowPlaintext = true
	}
	return config, host, nil
}

// imapAddress turns "host" or "host:port" into host:port (default 993).
func imapAddress(value string) (address, host string, err error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", "", errors.New("empty host")
	}
	if host, port, splitErr := net.SplitHostPort(value); splitErr == nil {
		if host == "" || port == "" {
			return "", "", fmt.Errorf("invalid address %q", value)
		}
		return value, host, nil
	}
	host = strings.Trim(value, "[]")
	if strings.ContainsAny(host, "/ ") {
		return "", "", fmt.Errorf("invalid address %q", value)
	}
	return net.JoinHostPort(host, defaultIMAPPort), host, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// importStatePath is the flag value or the default under the user config
// directory.
func importStatePath(flagValue string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("no --state given and no user config directory: %w", err)
	}
	return filepath.Join(configDir, "concord", stateFileName), nil
}

// readImportPassword reads one password from its file, then its environment
// variable, then a prompt. The password is returned, never printed.
func readImportPassword(sio IO, role, user, envName, filePath string) (string, error) {
	if filePath != "" {
		return readPasswordFile(filePath)
	}
	if value, found := sio.LookupEnv(envName); found && value != "" {
		return value, nil
	}
	prompt := fmt.Sprintf("Password for the %s account %s: ", role, user)
	if sio.PromptSecret != nil {
		return sio.PromptSecret(prompt)
	}
	if terminalFile, ok := sio.Stdin.(*os.File); ok && term.IsTerminal(int(terminalFile.Fd())) {
		return promptOnTerminal(sio, terminalFile, prompt)
	}
	return "", fmt.Errorf("no %s password: set %s, use a password file flag, or run in a terminal", role, envName)
}

func promptOnTerminal(sio IO, terminalFile *os.File, prompt string) (string, error) {
	printText(sio.Stderr, prompt)
	secret, err := term.ReadPassword(int(terminalFile.Fd()))
	printText(sio.Stderr, "\n")
	if err != nil {
		return "", fmt.Errorf("read password: %w", err)
	}
	if len(secret) == 0 {
		return "", errors.New("empty password")
	}
	return string(secret), nil
}

// readPasswordFile reads a password file that only its owner can read.
func readPasswordFile(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("password file: %w", err)
	}
	if info.Mode().Perm()&passwordFileMaxBit != 0 {
		return "", fmt.Errorf("password file %s is readable by other users; run chmod 600 on it", path)
	}
	data, err := os.ReadFile(path) //nolint:gosec // the path is the user's own flag
	if err != nil {
		return "", fmt.Errorf("password file: %w", err)
	}
	password := strings.TrimSpace(string(data))
	if password == "" {
		return "", fmt.Errorf("password file %s is empty", path)
	}
	return password, nil
}

// runImport opens the sessions and runs the importer. Ctrl-C stops it after
// the current message; the state is saved, so the next run continues.
func runImport(ctx context.Context, setup importSetup, sio IO) int {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	if setup.source.AllowPlaintext || setup.destination.AllowPlaintext {
		printText(sio.Stderr, "warning: --insecure-dev: plaintext IMAP to localhost\n")
	}
	state, err := mailimport.OpenState(setup.statePath)
	if err != nil {
		printText(sio.Stderr, "concordctl mailbox import: "+err.Error()+"\n")
		return ExitError
	}
	if setup.restart {
		state.Reset(setup.sourceKey)
	}
	source := imapdriver.New(withSystemTLS(setup.source, sio))
	defer closeQuietly(source)
	destination := imapdriver.New(withSystemTLS(setup.destination, sio))
	defer closeQuietly(destination)

	var scanner mailimport.Scanner // stays nil without a core URL: every message is then unscanned
	if setup.coreURL != "" {
		scanner = newCoreScanner(coreHTTPClient(sio), setup.coreURL, setup.destination.Username, setup.destination.Password)
	}
	if setup.options.AllowUnscanned && scanner == nil {
		printText(sio.Stderr, "warning: --allow-unscanned without a Mail Core URL: no message will be scanned for malware\n")
	}
	report, runErr := mailimport.New(source, destination, scanner, state, setup.options).Run(ctx)
	report.Write(sio.Stdout)
	if runErr != nil {
		printText(sio.Stderr, "concordctl mailbox import: stopped: "+runErr.Error()+"\n")
		return ExitError
	}
	if report.HasFailures() {
		return ExitError
	}
	return ExitOK
}

// withSystemTLS lets tests trust a private CA; otherwise it changes nothing.
func withSystemTLS(config imapdriver.Config, sio IO) imapdriver.Config {
	if sio.ImportTLS != nil {
		config.TLSConfig = sio.ImportTLS.Clone()
	}
	return config
}
