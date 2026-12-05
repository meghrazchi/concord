//go:build unix

package server_test

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/server"
)

// helperEnv makes the test binary act as a server process for
// TestSecondSignalForcesExit.
const helperEnv = "CONCORD_SERVER_SIGNAL_HELPER"

// TestSignalHelperProcess is not a real test: it runs server.Run with a long
// drain delay when started by TestSecondSignalForcesExit.
func TestSignalHelperProcess(t *testing.T) {
	t.Parallel()
	if os.Getenv(helperEnv) != "1" {
		t.Skip("helper process only")
	}
	err := server.Run(context.Background(), server.Options{
		Servers:       []*http.Server{server.New("127.0.0.1:0", http.NotFoundHandler(), server.Config{})},
		DrainDelay:    time.Minute,
		StartDraining: func() { fmt.Println("draining") },
		OnListening:   func(map[*http.Server]net.Addr) { fmt.Println("listening") },
	})
	fmt.Println("returned", err)
	os.Exit(0)
}

// TestSecondSignalForcesExit checks that a second SIGINT during the drain
// delay terminates the process instead of being swallowed.
func TestSecondSignalForcesExit(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestSignalHelperProcess$", "-test.count=1")
	cmd.Env = append(os.Environ(), helperEnv+"=1")
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	lines := bufio.NewScanner(out)
	waitFor := func(want string) {
		t.Helper()
		for lines.Scan() {
			if strings.TrimSpace(lines.Text()) == want {
				return
			}
		}
		require.FailNow(t, "helper output ended before "+want)
	}

	waitFor("listening")
	require.NoError(t, cmd.Process.Signal(os.Interrupt))
	waitFor("draining")
	start := time.Now()
	require.NoError(t, cmd.Process.Signal(os.Interrupt))
	for lines.Scan() {
		assert.NotContains(t, lines.Text(), "returned", "the drain delay was not interrupted")
	}
	err = cmd.Wait()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	assert.True(t, ws.Signaled(), "killed by the second signal")
	assert.Equal(t, syscall.SIGINT, ws.Signal())
	assert.Less(t, time.Since(start), 10*time.Second)
	assert.NotErrorIs(t, ctx.Err(), context.DeadlineExceeded)
}
