package ctl

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A confirmation that arrives before the local session is connected must
// never be answered "cannot elicit": the remote server would then accept a
// bare "confirm" argument instead of asking the human. It waits, and fails
// closed when the wait ends.
func TestElicitationBeforeTheLocalSessionFailsClosed(t *testing.T) {
	t.Parallel()
	handler := elicitationHandler(newLocalSession(), slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := handler(ctx, &mcp.ElicitRequest{Params: &mcp.ElicitParams{Message: "Send to 11 recipients?"}})
	require.Error(t, err)
	require.ErrorIs(t, err, context.Canceled)
	var rpcErr *jsonrpc.Error
	assert.False(t, errors.As(err, &rpcErr) && rpcErr.Code == codeElicitationUnsupported,
		"an unknown local session is not a client that cannot elicit")
}

func TestLocalSessionWaitReturnsTheSessionOnceSet(t *testing.T) {
	t.Parallel()
	local := newLocalSession()
	got := make(chan *mcp.ServerSession, 1)
	go func() {
		session, err := local.wait(t.Context())
		if err == nil {
			got <- session
		}
		close(got)
	}()
	session := &mcp.ServerSession{}
	local.set(session)
	assert.Same(t, session, <-got)
}
