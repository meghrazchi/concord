// Package health implements the /livez and /readyz endpoints every Concord
// service serves on its admin port.
//
// /livez reports that the process is running. /readyz runs the registered
// named checks (database, core reachability, …) concurrently with a timeout
// and reports 503 when any fails or once draining has started. Draining is
// the first step of the graceful shutdown contract (docs/DEPLOYMENT.md §4).
package health

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Check reports whether one dependency is usable. It must honor ctx.
type Check func(ctx context.Context) error

// DefaultTimeout bounds every readiness check when no timeout is configured.
const DefaultTimeout = 2 * time.Second

// Status values used in responses.
const (
	StatusOK       = "ok"
	StatusFailing  = "failing"
	StatusDraining = "draining"
)

// Response is the JSON body of /livez and /readyz.
type Response struct {
	// Status is "ok", "failing" or "draining".
	Status string `json:"status"`
	// Checks maps each check name to "ok" or "failing". Error messages are not
	// exposed.
	Checks map[string]string `json:"checks,omitempty"`
}

// Checker holds named readiness checks and the draining flag. The zero value
// is not usable; use New.
type Checker struct {
	timeout  time.Duration
	mu       sync.RWMutex
	checks   map[string]Check
	draining atomic.Bool
}

// New returns a Checker whose checks each run with timeout (DefaultTimeout
// when timeout <= 0).
func New(timeout time.Duration) *Checker {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Checker{timeout: timeout, checks: map[string]Check{}}
}

// ErrDuplicateCheck is returned when a check name is registered twice.
var ErrDuplicateCheck = errors.New("health: duplicate check name")

// ErrInvalidCheck is returned for an empty name or nil check.
var ErrInvalidCheck = errors.New("health: invalid check")

// Register adds a named readiness check.
func (c *Checker) Register(name string, check Check) error {
	if name == "" || check == nil {
		return ErrInvalidCheck
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, dup := c.checks[name]; dup {
		return ErrDuplicateCheck
	}
	c.checks[name] = check
	return nil
}

// StartDraining makes /readyz return 503 from now on. It is idempotent.
func (c *Checker) StartDraining() { c.draining.Store(true) }

// Draining reports whether draining has started.
func (c *Checker) Draining() bool { return c.draining.Load() }

// Ready runs every check and returns the aggregated response.
func (c *Checker) Ready(ctx context.Context) Response {
	if c.Draining() {
		return Response{Status: StatusDraining}
	}
	c.mu.RLock()
	names := make([]string, 0, len(c.checks))
	for n := range c.checks {
		names = append(names, n)
	}
	checks := make([]Check, len(names))
	slices.Sort(names)
	for i, n := range names {
		checks[i] = c.checks[n]
	}
	c.mu.RUnlock()

	results := make([]error, len(names))
	var wg sync.WaitGroup
	for i, check := range checks {
		wg.Go(func() {
			cctx, cancel := context.WithTimeout(ctx, c.timeout)
			defer cancel()
			results[i] = run(cctx, check)
		})
	}
	wg.Wait()

	resp := Response{Status: StatusOK, Checks: make(map[string]string, len(names))}
	for i, n := range names {
		if results[i] != nil {
			resp.Status = StatusFailing
			resp.Checks[n] = StatusFailing
			continue
		}
		resp.Checks[n] = StatusOK
	}
	return resp
}

// errPanicked marks a check that panicked; the panic is contained so one bad
// check cannot crash the admin server.
var errPanicked = errors.New("health: check panicked")

func run(ctx context.Context, check Check) error {
	done := make(chan error, 1)
	go func() {
		defer func() {
			if recover() != nil {
				done <- errPanicked
			}
		}()
		done <- check(ctx)
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return fmt.Errorf("health: check did not finish: %w", ctx.Err())
	}
}

// LivezHandler always answers 200 {"status":"ok"} while the process runs.
func (c *Checker) LivezHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		write(w, http.StatusOK, Response{Status: StatusOK})
	})
}

// ReadyzHandler answers 200 when every check passes, 503 otherwise or while
// draining.
func (c *Checker) ReadyzHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := c.Ready(r.Context())
		code := http.StatusOK
		if resp.Status != StatusOK {
			code = http.StatusServiceUnavailable
		}
		write(w, code, resp)
	})
}

// Mount registers GET /livez and GET /readyz on mux.
func (c *Checker) Mount(mux *http.ServeMux) {
	mux.Handle("GET /livez", c.LivezHandler())
	mux.Handle("GET /readyz", c.ReadyzHandler())
}

func write(w http.ResponseWriter, code int, resp Response) {
	body, err := json.Marshal(resp)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	if _, err := w.Write(append(body, '\n')); err != nil {
		return // the client went away; the status code was already sent
	}
}
