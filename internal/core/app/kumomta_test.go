package app_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/app"
	"github.com/meghrazchi/concord/internal/platform/logging"
	"github.com/meghrazchi/concord/internal/platform/mailq/natstest"
)

var verpSecret = strings.Repeat("v", 32)

func TestKumoMTAValidation(t *testing.T) {
	t.Parallel()
	kumo := func(extra map[string]string) map[string]string {
		env := map[string]string{
			"CONCORD_DISPATCH_DRIVER": "inline", "CONCORD_KEYS_DRIVER": "memory",
			"CONCORD_TRANSPORT_DRIVER": "kumomta", "CONCORD_KUMOMTA_URL": "http://kumomta:8000",
			"CONCORD_VERP_SECRETS": verpSecret,
		}
		for k, v := range extra {
			env[k] = v
		}
		return env
	}
	_, err := load(t, kumo(nil))
	require.NoError(t, err, "a development KumoMTA setup is valid without a relay address")

	cases := map[string]struct {
		env  map[string]string
		want []string
	}{
		"unknown transport":  {map[string]string{"CONCORD_TRANSPORT_DRIVER": "carrier-pigeon"}, []string{"CONCORD_TRANSPORT_DRIVER"}},
		"needs url":          {kumo(map[string]string{"CONCORD_KUMOMTA_URL": ""}), []string{"CONCORD_KUMOMTA_URL: is required"}},
		"bad url":            {kumo(map[string]string{"CONCORD_KUMOMTA_URL": "kumomta:8000"}), []string{"CONCORD_KUMOMTA_URL: must be an absolute"}},
		"needs verp secrets": {kumo(map[string]string{"CONCORD_VERP_SECRETS": ""}), []string{"CONCORD_VERP_SECRETS: is required"}},
		"short verp secret":  {kumo(map[string]string{"CONCORD_VERP_SECRETS": "short"}), []string{"CONCORD_VERP_SECRETS: must be"}},
		"two auths": {
			kumo(map[string]string{"CONCORD_KUMOMTA_TOKEN": "a", "CONCORD_KUMOMTA_USERNAME": "b"}),
			[]string{"CONCORD_KUMOMTA_TOKEN: set a bearer token"},
		},
		"zero timeout": {kumo(map[string]string{"CONCORD_KUMOMTA_TIMEOUT": "0s"}), []string{"CONCORD_KUMOMTA_TIMEOUT"}},
		"token needs verp": {
			map[string]string{"CONCORD_WORKER_TOKEN": testWorkerToken, "CONCORD_TRANSPORT_DRIVER": "kumomta"},
			[]string{"CONCORD_VERP_SECRETS: is required when CONCORD_WORKER_TOKEN"},
		},
		"short worker token": {map[string]string{"CONCORD_WORKER_TOKEN": "short"}, []string{"CONCORD_WORKER_TOKEN: must be at least 32"}},
		"prod": {
			kumo(map[string]string{"CONCORD_ENV": "prod", "CONCORD_KEYS_DRIVER": "local", "CONCORD_KEYS_LOCAL_KEKS": "k"}),
			[]string{"CONCORD_KUMOMTA_URL: must be https", "CONCORD_KUMOMTA_TOKEN: or CONCORD_KUMOMTA_USERNAME", "CONCORD_WORKER_TOKEN: is required"},
		},
		"nats checks kumomta too": {
			kumo(map[string]string{"CONCORD_DISPATCH_DRIVER": "nats", "CONCORD_NATS_URL": "nats://nats:4222", "CONCORD_KUMOMTA_URL": ""}),
			[]string{"CONCORD_KUMOMTA_URL: is required", "CONCORD_WORKER_TOKEN: is required"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := load(t, tc.env)
			require.Error(t, err)
			for _, w := range tc.want {
				assert.Contains(t, err.Error(), w)
			}
			assert.NotContains(t, err.Error(), verpSecret, "secrets never appear in errors")
		})
	}
}

func TestWireKumoMTATransport(t *testing.T) {
	t.Parallel()
	cfg := memoryConfig()
	cfg.DispatchDriver, cfg.TransportDriver = "inline", "kumomta"
	cfg.KumoMTAURL, cfg.VERPSecrets, cfg.KumoMTATimeout = "http://127.0.0.1:1", verpSecret, 1
	core, _ := wired(t, cfg)
	require.NotNil(t, core.Relay)

	for name, mutate := range map[string]func(*app.Config){
		"bad secrets":         func(c *app.Config) { c.VERPSecrets = "short" },
		"bad url":             func(c *app.Config) { c.KumoMTAURL = "::" },
		"results bad secrets": func(c *app.Config) { c.DispatchDriver, c.WorkerToken, c.VERPSecrets = "", testWorkerToken, "short" },
		"short worker token":  func(c *app.Config) { c.DispatchDriver, c.WorkerToken = "", "short" },
	} {
		bad := cfg
		mutate(&bad)
		d, err := app.Build(t.Context(), bad, nil)
		require.NoError(t, err)
		_, err = app.Wire(bad, d, logging.New(io.Discard, logging.Options{}))
		require.Error(t, err, name)
	}
}

// TestKumoMTAEndToEnd sends through the core to a fake KumoMTA, then feeds
// KumoMTA's bounce for the injected VERP sender back through
// DeliveryEventService: the recipient is bounced and suppressed.
func TestKumoMTAEndToEnd(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var senders []string
	kumo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			EnvelopeSender string `json:"envelope_sender"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		mu.Lock()
		senders = append(senders, in.EnvelopeSender)
		mu.Unlock()
		_, _ = io.WriteString(w, `{"success_count":1,"fail_count":0}`)
	}))
	t.Cleanup(kumo.Close)

	cfg := memoryConfig()
	cfg.DispatchDriver, cfg.TransportDriver, cfg.KumoMTAURL = "inline", "kumomta", kumo.URL
	cfg.VERPSecrets, cfg.WorkerToken, cfg.KumoMTATimeout = verpSecret, testWorkerToken, 5*time.Second
	core, _ := wired(t, cfg)
	require.NoError(t, core.Seed(t.Context(), cfg, logging.New(io.Discard, logging.Options{})))
	srv := httptest.NewServer(core.Handler)
	t.Cleanup(srv.Close)
	stop := core.Start(t.Context(), logging.New(io.Discard, logging.Options{}))
	t.Cleanup(func() { require.NoError(t, stop(t.Context())) })

	msgs := corev1connect.NewMessageServiceClient(srv.Client(), srv.URL)
	sent, err := msgs.SendMessage(t.Context(), bearer(&corev1.SendMessageRequest{
		From: "App <app@acme.test>", To: []string{"gone@example.org"},
		Subject: "Hello", Text: "Hi there", IdempotencyKey: "kumo-1",
	}))
	require.NoError(t, err)
	var sender string
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		if len(senders) == 1 {
			sender = senders[0]
		}
		return sender != ""
	}, 10*time.Second, 10*time.Millisecond)
	assert.True(t, strings.HasSuffix(sender, "@bounce.acme.test"))

	events := corev1connect.NewDeliveryEventServiceClient(srv.Client(), srv.URL)
	report := &corev1.RecordDeliveryResultsRequest{Results: []*corev1.DeliveryResult{{
		EventKey: "kumo-bounce-1", Kind: corev1.DeliveryResultKind_DELIVERY_RESULT_KIND_BOUNCE,
		ReturnPath: sender, Recipient: "gone@example.org", SmtpCode: 550, EnhancedStatus: "5.1.1", Diagnostic: "user unknown",
	}}}
	_, err = events.RecordDeliveryResults(t.Context(), bearer(report))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), "a tenant key cannot report delivery results")
	req := connect.NewRequest(report)
	req.Header().Set("Authorization", "Bearer "+testWorkerToken)
	res, err := events.RecordDeliveryResults(t.Context(), req)
	require.NoError(t, err)
	assert.Equal(t, uint32(1), res.Msg.GetRecorded())

	got, err := msgs.GetMessage(t.Context(), bearer(&corev1.GetMessageRequest{MessageId: sent.Msg.GetMessageId()}))
	require.NoError(t, err)
	assert.Equal(t, corev1.RecipientStatus_RECIPIENT_STATUS_BOUNCED, got.Msg.GetMessage().GetRecipients()[0].GetStatus())
	sups := corev1connect.NewSuppressionServiceClient(srv.Client(), srv.URL)
	chk, err := sups.CheckSuppression(t.Context(), bearer(&corev1.CheckSuppressionRequest{Email: "gone@example.org"}))
	require.NoError(t, err)
	assert.True(t, chk.Msg.GetSuppressed())
}

// TestWireServiceRPCsShareTheWorkerToken serves DeliveryService (nats
// dispatch) and DeliveryEventService (VERP secrets) behind the one
// CONCORD_WORKER_TOKEN; without VERP secrets only DeliveryService is served.
func TestWireServiceRPCsShareTheWorkerToken(t *testing.T) {
	t.Parallel()
	nats := natstest.Start(t)
	serve := func(t *testing.T, verpSecrets string) *httptest.Server {
		t.Helper()
		cfg := natsConfig(nats.ClientURL())
		cfg.VERPSecrets = verpSecrets
		core, _ := wired(t, cfg)
		srv := httptest.NewServer(core.Handler)
		t.Cleanup(srv.Close)
		return srv
	}
	worker := func(msg *corev1.RecordDeliveryResultsRequest) *connect.Request[corev1.RecordDeliveryResultsRequest] {
		req := connect.NewRequest(msg)
		req.Header().Set("Authorization", "Bearer "+testWorkerToken)
		return req
	}
	deliver := func(srv *httptest.Server, token string) error {
		req := connect.NewRequest(&corev1.DeliverMessageRequest{OrgId: "nope", MessageId: "nope"})
		req.Header().Set("Authorization", "Bearer "+token)
		_, err := corev1connect.NewDeliveryServiceClient(srv.Client(), srv.URL).DeliverMessage(t.Context(), req)
		return err
	}

	srv := serve(t, verpSecret)
	events := corev1connect.NewDeliveryEventServiceClient(srv.Client(), srv.URL)
	res, err := events.RecordDeliveryResults(t.Context(), worker(&corev1.RecordDeliveryResultsRequest{}))
	require.NoError(t, err)
	assert.Zero(t, res.Msg.GetRecorded())
	_, err = events.RecordDeliveryResults(t.Context(), bearer(&corev1.RecordDeliveryResultsRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(deliver(srv, testWorkerToken)), "the worker token passes DeliveryService's interceptor")
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(deliver(srv, seedKey)))

	srv = serve(t, "")
	_, err = corev1connect.NewDeliveryEventServiceClient(srv.Client(), srv.URL).
		RecordDeliveryResults(t.Context(), worker(&corev1.RecordDeliveryResultsRequest{}))
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err), "no ingestion without VERP secrets")
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(deliver(srv, testWorkerToken)))
}
