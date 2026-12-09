package app_test

import (
	"bytes"
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/platform/service"
)

// runExact runs concord-core with exactly env as its environment (nothing
// inherited, no test defaults).
func runExact(ctx context.Context, env map[string]string, args ...string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = app.Main(ctx, app.Options{
		Program: service.Program{Environ: env, Stdout: &out, Stderr: &errOut},
		Args:    args,
	})
	return code, out.String(), errOut.String()
}

// TestMigrateNeedsOnlyItsOwnConfig proves the migration Job runs with the
// minimal environment of docs/DEPLOYMENT.md §5: in prod, with no KEK,
// token, S3, Valkey or driver variable, the command gets past configuration
// and reaches the database, where the full core configuration is refused.
func TestMigrateNeedsOnlyItsOwnConfig(t *testing.T) {
	t.Parallel()
	minimal := map[string]string{"CONCORD_ENV": "prod", "CONCORD_DATABASE_URL": unreachable}

	code, _, errOut := runExact(t.Context(), minimal, "migrate", "up")
	assert.Equal(t, service.ExitRuntime, code, errOut)
	assert.Contains(t, errOut, "concord-core migrate: migrate: postgres", "failed at the database, not at configuration")
	assert.NotContains(t, errOut, "pw@", "the DSN is never printed")

	// The server refuses the same environment: it needs the full core
	// configuration.
	code, _, errOut = runExact(t.Context(), minimal)
	assert.Equal(t, service.ExitConfigError, code)
	assert.Contains(t, errOut, "CONCORD_")

	// Variables of the full configuration are not read, even when invalid.
	noisy := map[string]string{
		"CONCORD_ENV": "prod", "CONCORD_DATABASE_URL": unreachable,
		"CONCORD_KEYS_DRIVER": "bogus", "CONCORD_STORE_DRIVER": "memory", "CONCORD_BLOB_DRIVER": "s3",
	}
	code, _, errOut = runExact(t.Context(), noisy, "migrate")
	assert.Equal(t, service.ExitRuntime, code, errOut)
	assert.NotContains(t, errOut, "CONCORD_KEYS_DRIVER")
}

func TestMigrateConfigErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		env  map[string]string
		args []string
		want string
	}{
		{"no url", map[string]string{"CONCORD_ENV": "prod"}, nil, "CONCORD_DATABASE_URL: is required"},
		{"blank url", map[string]string{"CONCORD_DATABASE_URL": "  "}, nil, "CONCORD_DATABASE_URL: is required"},
		{"bad url", map[string]string{"CONCORD_DATABASE_URL": "postgres://u:secret@[::1"}, nil, "not a valid PostgreSQL connection string"},
		{"timeout", map[string]string{"CONCORD_DATABASE_URL": unreachable, "CONCORD_MIGRATE_TIMEOUT": "0s"}, nil, "CONCORD_MIGRATE_TIMEOUT"},
		{"timeout too long", map[string]string{"CONCORD_DATABASE_URL": unreachable, "CONCORD_MIGRATE_TIMEOUT": "48h"}, nil, "CONCORD_MIGRATE_TIMEOUT"},
		{"base", map[string]string{"CONCORD_DATABASE_URL": unreachable, "CONCORD_LOG_LEVEL": "loud"}, nil, "CONCORD_LOG_LEVEL"},
		{"usage first", map[string]string{}, []string{"down"}, "only \"migrate up\""},
		{"extra args", map[string]string{"CONCORD_DATABASE_URL": unreachable}, []string{"up", "now"}, "only \"migrate up\""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			code, _, errOut := runExact(t.Context(), tt.env, append([]string{"migrate"}, tt.args...)...)
			assert.Equal(t, 2, code)
			assert.Contains(t, errOut, tt.want)
			assert.NotContains(t, errOut, "secret")
		})
	}
}

// TestMigrateTimeout proves CONCORD_MIGRATE_TIMEOUT bounds a run against a
// server that accepts the connection and never answers.
func TestMigrateTimeout(t *testing.T) {
	t.Parallel()
	var lc net.ListenConfig
	listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var (
		mu     sync.Mutex
		conns  []net.Conn
		closed bool
	)
	t.Cleanup(func() {
		_ = listener.Close()
		mu.Lock()
		defer mu.Unlock()
		closed = true
		for _, c := range conns {
			_ = c.Close()
		}
	})
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			if closed {
				_ = c.Close()
			} else {
				conns = append(conns, c) // held open and silent until cleanup
			}
			mu.Unlock()
		}
	}()
	env := map[string]string{
		"CONCORD_DATABASE_URL":    "postgres://concord_migrator:pw@" + listener.Addr().String() + "/concord?connect_timeout=60&sslmode=disable",
		"CONCORD_MIGRATE_TIMEOUT": "300ms",
	}
	start := time.Now()
	code, _, errOut := runExact(t.Context(), env, "migrate", "up")
	assert.Equal(t, service.ExitRuntime, code)
	assert.Contains(t, errOut, "deadline exceeded")
	assert.Less(t, time.Since(start), 30*time.Second)
}
