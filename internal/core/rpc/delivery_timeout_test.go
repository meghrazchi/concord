package rpc_test

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/platform/mailq"
	"github.com/meghrazchi/concord/internal/platform/server"
)

// slowDeliverer takes delay and records whether its context ended early.
type slowDeliverer struct {
	delay    time.Duration
	canceled chan bool
	deadline chan time.Duration
}

func (s *slowDeliverer) Deliver(ctx context.Context, _ model.OrgID, _ model.MessageID, _ rpc.DeliveryAttempt) (rpc.DeliveryResult, error) {
	dl, ok := ctx.Deadline()
	if !ok {
		s.deadline <- -1
	} else {
		s.deadline <- time.Until(dl)
	}
	select {
	case <-time.After(s.delay):
		s.canceled <- false
		return rpc.DeliveryResult{Sent: 1}, nil
	case <-ctx.Done():
		s.canceled <- true
		return rpc.DeliveryResult{}, ctx.Err()
	}
}

// TestDeliveryOutlivesServerWriteTimeout is the regression for a delivery
// cut off by the core's server-wide WriteTimeout (30 s by default, below
// the worker's call timeout): over h2c the timeout reset the stream and
// canceled the delivery mid-SMTP. DeliveryService has its own deadline.
func TestDeliveryOutlivesServerWriteTimeout(t *testing.T) {
	t.Parallel()
	for name, h2c := range map[string]bool{"h2c": true, "http1": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			deliverer := &slowDeliverer{delay: 600 * time.Millisecond, canceled: make(chan bool, 1), deadline: make(chan time.Duration, 1)}
			auth, err := rpc.NewServiceToken(rpc.WorkerService, workerToken)
			require.NoError(t, err)
			mux := http.NewServeMux()
			require.NoError(t, rpc.Mount(mux, rpc.Services{
				Authenticator: identStubAuth{}, Delivery: rpc.NewDeliveryHandler(deliverer, nil), ServiceAuthenticator: auth,
			}))
			cfg := server.DefaultConfig()
			cfg.WriteTimeout = 150 * time.Millisecond
			srv := server.New("", mux, cfg)
			listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
			require.NoError(t, err)
			go func() { _ = srv.Serve(listener) }()
			t.Cleanup(func() { _ = srv.Close() })

			var p http.Protocols
			if h2c {
				p.SetUnencryptedHTTP2(true)
			} else {
				p.SetHTTP1(true)
			}
			client := corev1connect.NewDeliveryServiceClient(&http.Client{Transport: &http.Transport{Protocols: &p}}, "http://"+listener.Addr().String())
			resp, err := client.DeliverMessage(t.Context(), deliverReq(workerToken, &corev1.DeliverMessageRequest{OrgId: delivOrg, MessageId: delivMsg, Attempt: 1}))
			require.NoError(t, err)
			assert.Equal(t, uint32(1), resp.Msg.GetOutcomes().GetSent())
			assert.False(t, <-deliverer.canceled, "the delivery ran to completion")
			left := <-deliverer.deadline
			assert.Positive(t, left, "the use case always has a deadline")
			assert.LessOrEqual(t, left, mailq.MaxDeliverCallTimeout)
		})
	}
	assert.Greater(t, rpc.DeliveryWriteTimeout, mailq.MaxDeliverCallTimeout)
}
