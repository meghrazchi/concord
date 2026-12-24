package ctl

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/meghrazchi/concord/pkg/concord"
)

const privacyUsage = `Usage: concordctl privacy export create [--subject organization|user] [--json]
       concordctl privacy export list [--limit <n>] [--cursor <token>] [--json]
       concordctl privacy export get [--json] <export_id>
       concordctl privacy export download --out <file> <export_id>

Data exports (docs/COMPLIANCE.md section 2). An export is built in the
background; poll it with "get" until its status is completed, then download
the ZIP archive. The archive is deleted 24 hours after it is built. A download
never overwrites a file.

Environment:
  CONCORD_API_KEY  an API key with privacy:export (the owner and admin roles);
                   never printed
  CONCORD_API_URL  the API origin; default https://api.concord.email
`

func runPrivacy(ctx context.Context, args []string, sio IO) int {
	if len(args) > 0 && (args[0] == "help" || args[0] == "-h" || args[0] == "-help" || args[0] == "--help") {
		printText(sio.Stdout, privacyUsage)
		return ExitOK
	}
	if len(args) < 2 || args[0] != "export" {
		printText(sio.Stderr, privacyUsage)
		return ExitUsage
	}
	switch action := args[1]; action {
	case "create", "list", "get", "download":
		return runPrivacyExport(ctx, action, args[2:], sio)
	default:
		printText(sio.Stderr, fmt.Sprintf("concordctl privacy export: unknown action %q\n\n%s", action, privacyUsage))
		return ExitUsage
	}
}

type privacyFlags struct {
	subject, out, cursor string
	limit                int
	asJSON               bool
	timeout              time.Duration
}

func runPrivacyExport(ctx context.Context, action string, args []string, sio IO) int {
	command := "privacy export " + action
	var parsed privacyFlags
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.Usage = func() { printText(sio.Stderr, privacyUsage) }
	flags.StringVar(&parsed.subject, "subject", concord.ExportOrganization, "organization or user (create)")
	flags.StringVar(&parsed.out, "out", "", "the file to write (download)")
	flags.StringVar(&parsed.cursor, "cursor", "", "continue a list after this cursor")
	flags.IntVar(&parsed.limit, "limit", 0, "exports per page (list)")
	flags.BoolVar(&parsed.asJSON, "json", false, "print as JSON")
	flags.DurationVar(&parsed.timeout, "timeout", 2*time.Minute, "timeout of the call")
	flags.SetOutput(sio.Stderr)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	wanted := 0
	if action == "get" || action == "download" {
		wanted = 1
	}
	if flags.NArg() != wanted {
		return settingsUsageError(sio, command, fmt.Sprintf("expected %d argument(s), got %d", wanted, flags.NArg()))
	}
	if action == "download" && parsed.out == "" {
		return settingsUsageError(sio, command, "--out is required")
	}
	client, err := newAPIClient(sio)
	if err != nil {
		return settingsUsageError(sio, command, err.Error())
	}
	ctx, cancel := context.WithTimeout(ctx, parsed.timeout)
	defer cancel()

	switch action {
	case "list":
		return listExports(ctx, client, parsed, sio)
	case "download":
		return downloadExport(ctx, client, flags.Arg(0), parsed.out, sio)
	}
	var export *concord.PrivacyExport
	if action == "create" {
		export, err = client.CreatePrivacyExport(ctx, parsed.subject)
	} else {
		export, err = client.GetPrivacyExport(ctx, flags.Arg(0))
	}
	if err != nil {
		return apiFailure(sio, command, err)
	}
	if parsed.asJSON {
		return printJSON(sio, export)
	}
	printText(sio.Stdout, describeExport(export))
	return ExitOK
}

func listExports(ctx context.Context, client *concord.Client, parsed privacyFlags, sio IO) int {
	const command = "privacy export list"
	page, err := client.ListPrivacyExports(ctx, &concord.ListOptions{Limit: parsed.limit, Cursor: parsed.cursor})
	if err != nil {
		return apiFailure(sio, command, err)
	}
	if parsed.asJSON {
		return printJSON(sio, page)
	}
	var text strings.Builder
	for i := range page.Data {
		text.WriteString(describeExport(&page.Data[i]))
	}
	if len(page.Data) == 0 {
		text.WriteString("no exports\n")
	}
	if page.NextCursor != "" {
		text.WriteString("next: --cursor " + page.NextCursor + "\n")
	}
	printText(sio.Stdout, text.String())
	return ExitOK
}

func downloadExport(ctx context.Context, client *concord.Client, id, path string, sio IO) int {
	const command = "privacy export download"
	archive, err := client.DownloadPrivacyExport(ctx, id)
	if err != nil {
		return apiFailure(sio, command, err)
	}
	if err := writeNewFile(path, archive); err != nil {
		printText(sio.Stderr, fmt.Sprintf("concordctl %s: %v\n", command, err))
		return ExitError
	}
	printText(sio.Stdout, fmt.Sprintf("wrote %d bytes to %s\n", len(archive), path))
	return ExitOK
}

// writeNewFile writes an archive readable by its owner only; it holds
// personal data.
func writeNewFile(path string, content []byte) (err error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // the operator names the file
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%s already exists", path)
	}
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	if _, err = file.Write(content); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

func describeExport(export *concord.PrivacyExport) string {
	line := fmt.Sprintf("%s  %-12s %s", export.ID, export.Subject, export.Status)
	if export.SizeBytes > 0 {
		line += fmt.Sprintf("  %d bytes", export.SizeBytes)
	}
	if export.ExpiresAt != nil {
		line += "  expires " + export.ExpiresAt.UTC().Format(time.RFC3339)
	}
	if export.FailureCode != nil {
		line += "  " + *export.FailureCode
	}
	return line + "\n"
}
