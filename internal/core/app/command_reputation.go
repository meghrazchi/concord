package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/reputation"
	"github.com/meghrazchi/concord/internal/core/transport/kumomta"
	"github.com/meghrazchi/concord/internal/platform/logging"
)

// withCore builds and wires the core for a one-shot command and runs fn.
func withCore(ctx context.Context, cfg Config, stderr io.Writer, fn func(*Core) error) (err error) {
	log := logging.New(stderr, logging.Options{Level: cfg.LogLevel, Service: cfg.ServiceName})
	d, err := Build(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, d.Close(context.WithoutCancel(ctx))) }()
	core, err := Wire(cfg, d, log)
	if err != nil {
		return err
	}
	return fn(core)
}

// runReputation runs "reputation reset": a platform operator closes a
// breaker (or releases a volume hold) after reviewing it
// (docs/runbooks/breaker-tripped.md). The reset is audited in the
// organization's log as circuit_breaker.<scope>.reset.
func runReputation(ctx context.Context, cfg Config, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "reset" {
		return fmt.Errorf("%w: only \"reputation reset\" is supported", errUsage)
	}
	fs := flag.NewFlagSet("reputation reset", flag.ContinueOnError)
	fs.SetOutput(stderr)
	org := fs.String("org", "", "organization ID (required)")
	scope := fs.String("scope", "organization", "organization, domain or volume")
	stream := fs.String("stream", "", "transactional or marketing (organization and domain scopes)")
	dom := fs.String("domain", "", "sending domain ID (domain scope)")
	exempt := fs.Duration("exempt", 0, "volume scope: suspend the anomaly detector this long (default 24h)")
	if err := fs.Parse(args[1:]); err != nil {
		return fmt.Errorf("%w: %w", errUsage, err)
	}
	if fs.NArg() > 0 || *exempt < 0 {
		return fmt.Errorf("%w: no positional arguments are accepted and -exempt must not be negative", errUsage)
	}
	var subj model.ReputationSubject
	switch model.ReputationScope(*scope) {
	case model.ScopeOrganization:
		subj = model.OrgSubject(model.OrgID(*org), model.Stream(*stream))
	case model.ScopeDomain:
		subj = model.DomainSubject(model.OrgID(*org), model.DomainID(*dom), model.Stream(*stream))
	case model.ScopeVolume:
		subj = model.VolumeSubject(model.OrgID(*org))
	default:
		return fmt.Errorf("%w: -scope must be organization, domain or volume", errUsage)
	}
	if _, err := model.ParseOrgID(*org); err != nil || subj.Validate() != nil {
		return fmt.Errorf("%w: -org (and -stream, -domain for the scope) must be valid", errUsage)
	}
	return withCore(ctx, cfg, stderr, func(c *Core) error {
		b, err := c.Reputation.Reset(ctx, subj, *exempt)
		if err != nil {
			return fmt.Errorf("reset: %w", err)
		}
		_, _ = fmt.Fprintf(stdout, "breaker %s is %s", subj.Key(), b.State)
		if !b.ExemptUntil.IsZero() {
			_, _ = fmt.Fprintf(stdout, "; anomaly detector suspended until %s", b.ExemptUntil.Format(time.RFC3339))
		}
		_, _ = fmt.Fprintln(stdout)
		return nil
	})
}

// runEgress runs "egress list", "egress sync", "egress render",
// "egress blocklist" and "egress release".
func runEgress(ctx context.Context, cfg Config, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("%w: egress needs list, sync, render, blocklist or release", errUsage)
	}
	if args[0] == "blocklist" || args[0] == "release" {
		return runBlocklist(ctx, cfg, args, stdout, stderr)
	}
	var render string
	switch args[0] {
	case "list", "sync":
		if len(args) > 1 {
			return fmt.Errorf("%w: egress %s takes no arguments", errUsage, args[0])
		}
	case "render":
		fs := flag.NewFlagSet("egress render", flag.ContinueOnError)
		fs.SetOutput(stderr)
		file := fs.String("file", "", "egress or shaping (required)")
		if err := fs.Parse(args[1:]); err != nil {
			return fmt.Errorf("%w: %w", errUsage, err)
		}
		if (*file != "egress" && *file != "shaping") || fs.NArg() > 0 {
			return fmt.Errorf("%w: -file must be egress or shaping", errUsage)
		}
		render = *file
	default:
		return fmt.Errorf("%w: egress needs list, sync or render", errUsage)
	}
	if args[0] == "sync" && cfg.EgressInventoryFile == "" {
		return fmt.Errorf("%w: CONCORD_EGRESS_INVENTORY_FILE is required", errUsage)
	}
	return withCore(ctx, cfg, stderr, func(c *Core) error {
		if err := loadEgress(ctx, cfg, c.Warmup, args[0] == "sync"); err != nil {
			return err
		}
		return writeEgress(stdout, c.Warmup, render)
	})
}

// loadEgress syncs the inventory file (sync) or rereads the stored
// inventory.
func loadEgress(ctx context.Context, cfg Config, warmup *reputation.Warmup, sync bool) error {
	if !sync {
		if err := warmup.Refresh(ctx); err != nil {
			return fmt.Errorf("egress: %w", err)
		}
		return nil
	}
	declared, _, err := readInventory(cfg.EgressInventoryFile)
	if err != nil {
		return err
	}
	if err := warmup.Sync(ctx, declared); err != nil {
		return fmt.Errorf("sync: %w", err)
	}
	return nil
}

// writeEgress prints the inventory as a table, or renders a KumoMTA file.
func writeEgress(stdout io.Writer, w *reputation.Warmup, render string) error {
	var text string
	switch render {
	case "egress":
		text = kumomta.RenderEgress(w.IPs(), w.Schedule())
	case "shaping":
		text = kumomta.RenderShaping(w.IPs(), w.Schedule())
	default:
		return printEgress(stdout, w.IPs(), w.Schedule())
	}
	_, err := io.WriteString(stdout, text)
	return err //nolint:wrapcheck // a write to stdout
}

// printEgress prints the inventory as a table.
func printEgress(out io.Writer, ips []model.EgressIP, schedule model.WarmupSchedule) error {
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(table, "IP\tPOOL\tHOSTNAME\tSTATUS\tSTAGE\tDAILY CAP\tSTAGE DAY")
	for i := range ips {
		ip := &ips[i]
		capText, day := "-", "-"
		if ip.Status == model.EgressWarming {
			capText = strconv.Itoa(schedule.Cap(ip.WarmupStage))
		}
		if !ip.StageDay.IsZero() {
			day = ip.StageDay.Format(time.DateOnly)
		}
		_, _ = fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%d/%d\t%s\t%s\n", ip.IP, ip.Pool, ip.Hostname, ip.Status,
			ip.WarmupStage, schedule.Stages(), capText, day)
	}
	return table.Flush() //nolint:wrapcheck // a write to stdout
}

// runBlocklist runs "egress blocklist" (one watchdog pass) and "egress
// release -ip IP" (docs/runbooks/ip-blocklisted.md).
func runBlocklist(ctx context.Context, cfg Config, args []string, stdout, stderr io.Writer) error {
	var addr netip.Addr
	if args[0] == "release" {
		fs := flag.NewFlagSet("egress release", flag.ContinueOnError)
		fs.SetOutput(stderr)
		ip := fs.String("ip", "", "the quarantined egress IP (required)")
		if err := fs.Parse(args[1:]); err != nil {
			return fmt.Errorf("%w: %w", errUsage, err)
		}
		a, err := netip.ParseAddr(*ip)
		if err != nil || fs.NArg() > 0 {
			return fmt.Errorf("%w: -ip must be an IP address", errUsage)
		}
		addr = a.Unmap()
	} else if len(args) > 1 {
		return fmt.Errorf("%w: egress blocklist takes no arguments", errUsage)
	}
	if strings.TrimSpace(cfg.DNSBLZones) == "" {
		return fmt.Errorf("%w: CONCORD_DNSBL_ZONES is required", errUsage)
	}
	return withCore(ctx, cfg, stderr, func(c *Core) error {
		if addr.IsValid() {
			results, err := c.Watchdog.Release(ctx, addr)
			printBlocklist(stdout, results)
			if err != nil {
				return fmt.Errorf("release: %w", err)
			}
			_, _ = fmt.Fprintf(stdout, "%s released: warming\n", addr)
			return nil
		}
		pass, err := c.Watchdog.RunOnce(ctx)
		printBlocklist(stdout, append(pass.Listed, pass.Failed...))
		for _, q := range pass.Quarantined {
			_, _ = fmt.Fprintf(stdout, "%s quarantined\n", q)
		}
		_, _ = fmt.Fprintf(stdout, "checked %d IPs: %d listings, %d failed lookups\n", pass.Checked, len(pass.Listed), len(pass.Failed))
		if err != nil {
			return fmt.Errorf("blocklist: %w", err)
		}
		if len(pass.Listed) > 0 || len(pass.Failed) > 0 {
			return errProblems
		}
		return nil
	})
}

// errProblems makes a command exit non-zero after printing its findings.
var errProblems = errors.New("problems found (see above)")

func printBlocklist(out io.Writer, results []ports.BlocklistResult) {
	for _, r := range results {
		state := "clean"
		switch {
		case r.Listed:
			state = "LISTED"
		case r.Failed:
			state = "LOOKUP FAILED"
		}
		_, _ = fmt.Fprintf(out, "%s\t%s\t%s\t%s\n", r.IP, r.List, state, r.Detail)
	}
}
