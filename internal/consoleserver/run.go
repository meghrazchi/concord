package consoleserver

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	"github.com/meghrazchi/concord/internal/platform/config"
	"github.com/meghrazchi/concord/internal/platform/service"
)

// hstsValue is sent outside dev, where the console is only reachable over
// TLS; two years, subdomains included, no preload (a decision for the domain
// owner, not for a file server).
const hstsValue = "max-age=63072000; includeSubDomains"

// kodataSiteDir and kodataHeadersFile are where the build puts the export
// inside the ko data directory (scripts/stage-console-kodata.sh).
const (
	kodataSiteDir     = "site"
	kodataHeadersFile = "headers.json"
)

// Config is the configuration of a console file server.
type Config struct {
	config.Base
	// SiteDir is the directory of the export, its out/ directory
	// (CONCORD_CONSOLE_SITE_DIR). Defaults to site/ in the ko data directory
	// (KO_DATA_PATH), where the image carries it.
	SiteDir string `env:"CONSOLE_SITE_DIR,required"`
	// HeadersFile is the export's csp/headers.json
	// (CONCORD_CONSOLE_HEADERS_FILE). Defaults to headers.json in the ko data
	// directory.
	HeadersFile string `env:"CONSOLE_HEADERS_FILE,required"`
}

// Run serves the console export described by the environment under the
// program's name (environ replaces the process environment when non-nil) and
// returns the exit code. It is the whole of cmd/console and cmd/staff-console.
func Run(ctx context.Context, program service.Program, environ map[string]string) int {
	defaults := map[string]string{"SERVICE_NAME": program.Name}
	kodata := os.Getenv("KO_DATA_PATH")
	if environ != nil {
		kodata = environ["KO_DATA_PATH"]
	}
	if kodata != "" {
		defaults["CONSOLE_SITE_DIR"] = filepath.Join(kodata, kodataSiteDir)
		defaults["CONSOLE_HEADERS_FILE"] = filepath.Join(kodata, kodataHeadersFile)
	}
	opts := []config.Option{config.WithDefaults(defaults)}
	if environ != nil {
		opts = append(opts, config.WithEnvironment(environ))
	}
	var cfg Config
	if err := config.Load(&cfg, opts...); err != nil {
		return service.ReportConfigError(program, err)
	}
	return service.RunProgram(ctx, program, cfg.Base, Setup(cfg))
}

// Setup loads the export and returns the service setup that serves it.
func Setup(cfg Config) service.Setup {
	return func(ctx context.Context, deps service.Deps) (http.Handler, error) {
		headers, err := os.ReadFile(cfg.HeadersFile)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", cfg.HeadersFile, err)
		}
		hsts := ""
		if cfg.Env != config.EnvDev {
			hsts = hstsValue
		}
		site, err := LoadSite(os.DirFS(cfg.SiteDir), headers, hsts)
		if err != nil {
			return nil, err
		}
		deps.Logger.InfoContext(ctx, "console export loaded", "files", site.Files, "bytes", site.Bytes)
		return site.Handler(), nil
	}
}
