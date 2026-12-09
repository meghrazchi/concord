//go:build integration

package valkey_test

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
	"github.com/meghrazchi/concord/internal/core/ratelimit/valkey"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

// image is the Valkey image of the integration tests (deploy/compose runs
// the same major version).
const image = "valkey/valkey:8-alpine"

// password protects the throwaway container (never used outside tests).
const password = "valkey-test-only" // gitleaks:allow

var (
	addr string
	db   atomic.Int64
)

func TestMain(m *testing.M) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	container, err := testcontainers.Run(ctx, image,
		testcontainers.WithExposedPorts("6379/tcp"),
		testcontainers.WithCmd("valkey-server", "--requirepass", password, "--databases", "64"),
		testcontainers.WithWaitStrategy(wait.ForListeningPort("6379/tcp")),
	)
	if err == nil {
		var ep string
		ep, err = container.PortEndpoint(ctx, "6379/tcp", "")
		addr = ep
	}
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "valkey container:", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = testcontainers.TerminateContainer(container)
	os.Exit(code)
}

// newLimiter returns a limiter on a database of its own.
func newLimiter(t *testing.T, clk ports.Clock) *valkey.Limiter {
	t.Helper()
	n := db.Add(1) % 64
	l, err := valkey.New(valkey.Config{URL: fmt.Sprintf("valkey://:%s@%s/%d", password, addr, n), Timeout: 5 * time.Second}, clk)
	require.NoError(t, err)
	t.Cleanup(l.Close)
	return l
}

func TestContract(t *testing.T) {
	t.Parallel()
	porttest.RunRateLimiterSuite(t, func(t *testing.T, clk ports.Clock) ports.RateLimiter {
		t.Helper()
		return newLimiter(t, clk)
	})
}

func TestConcurrentCallersNeverExceedTheLimit(t *testing.T) {
	t.Parallel()
	l := newLimiter(t, clock.Real{})
	limit := ports.RateLimit{Limit: 250, Window: time.Hour}
	var granted, failed atomic.Int64
	var wg sync.WaitGroup
	for range 1000 {
		wg.Go(func() {
			d, err := l.Allow(context.Background(), "integration:shared", limit, 1)
			if err != nil {
				failed.Add(1)
			} else if d.Allowed {
				granted.Add(1)
			}
		})
	}
	wg.Wait()
	require.Zero(t, failed.Load())
	assert.Equal(t, int64(limit.Limit), granted.Load())
}

func TestWrongPasswordIsUnavailable(t *testing.T) {
	t.Parallel()
	l, err := valkey.New(valkey.Config{URL: "valkey://:wrong@" + addr}, clock.Real{})
	require.NoError(t, err)
	t.Cleanup(l.Close)
	require.ErrorIs(t, l.Ping(t.Context()), model.ErrUnavailable)
}
