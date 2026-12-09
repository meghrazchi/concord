package testnet_test

import (
	"errors"
	"io"
	"net"
	"net/http"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/platform/testnet"
)

func TestDeadAddrResetsEveryConnection(t *testing.T) {
	t.Parallel()
	addr := testnet.DeadAddr(t)
	for range 3 {
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
		if err != nil {
			continue // refused or reset during the handshake: also down
		}
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
		_, err = conn.Read(make([]byte, 1))
		require.Error(t, err, "a dead server sends nothing")
		var netErr net.Error
		if errors.As(err, &netErr) {
			require.False(t, netErr.Timeout(), "the connection is reset, not left hanging")
		}
		_ = conn.Close()
	}
}

func TestDeadAddrKeepsThePortReserved(t *testing.T) {
	t.Parallel()
	addr := testnet.DeadAddr(t)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
	if err == nil {
		_ = listener.Close()
	}
	require.Error(t, err, "another server must not take the reserved port")
}

func TestDeadURLFailsHTTPRequests(t *testing.T) {
	t.Parallel()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, testnet.DeadURL(t), http.NoBody)
	require.NoError(t, err)
	client := &http.Client{Timeout: 5 * time.Second}
	response, err := client.Do(request)
	if err == nil {
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	require.Error(t, err)
}

func TestRefusingHTTPClientRefusesTheDial(t *testing.T) {
	t.Parallel()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://server.invalid/", http.NoBody)
	require.NoError(t, err)
	response, err := testnet.RefusingHTTPClient().Do(request)
	if err == nil {
		_ = response.Body.Close()
	}
	var opErr *net.OpError
	require.ErrorAs(t, err, &opErr)
	require.Equal(t, "dial", opErr.Op)
	require.ErrorIs(t, err, syscall.ECONNREFUSED)
}

func TestUnreachableAddrFailsTheDial(t *testing.T) {
	t.Parallel()
	_, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", testnet.UnreachableAddr)
	var opErr *net.OpError
	require.ErrorAs(t, err, &opErr)
	require.Equal(t, "dial", opErr.Op)
}
