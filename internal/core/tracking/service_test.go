package tracking_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/meghrazchi/concord/internal/core/idgen"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/core/tracking"
	"github.com/meghrazchi/concord/internal/platform/clock"
)

const (
	domID = model.DomainID("dom_01JE5Z3W3Q8V7K2N4M6P8R0T2A")
	orgB  = model.OrgID("org_01JE5Z3W3Q8V7K2N4M6P8R0T2B")
	human = "Mozilla/5.0 (Windows NT 10.0) AppleWebKit/537.36 Chrome/120 Safari/537.36"
	dest  = "https://shop.acme.test/sale?id=7"
	mpp   = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko)"
	scan  = "Proofpoint URL Defense"
)

type svcFixture struct {
	store  *memory.Store
	codec  *tracking.Codec
	svc    *tracking.Service
	clk    *clock.Manual
	logs   *bytes.Buffer
	reader *sdkmetric.ManualReader
}

func newSvc(t *testing.T, wrap func(*memory.Store) ports.Transactor, mutate func(*model.Domain)) *svcFixture {
	t.Helper()
	ctx := t.Context()
	fixture := &svcFixture{store: memory.New(), codec: newCodec(t, secretA), logs: &bytes.Buffer{}, reader: sdkmetric.NewManualReader()}
	require.NoError(t, fixture.store.CreateOrganization(ctx, model.Organization{ID: org, Slug: "a", CreatedAt: epoch}))
	require.NoError(t, fixture.store.CreateOrganization(ctx, model.Organization{ID: orgB, Slug: "b", CreatedAt: epoch}))
	domain := model.Domain{ID: domID, OrgID: org, Name: "acme.test", Status: model.DomainActive, CreatedAt: epoch, TrackingEnabled: true}
	if mutate != nil {
		mutate(&domain)
	}
	require.NoError(t, fixture.store.CreateDomain(ctx, org, domain))
	m := model.Message{ID: msg, OrgID: org, DomainID: domID, Stream: model.StreamMarketing, Source: model.SourceREST, From: "news@acme.test", CreatedAt: epoch}
	for _, r := range []string{"ana@example.org", "bo@example.org"} {
		m.Recipients = append(m.Recipients, model.Recipient{Email: r, Type: model.RecipientTo, Status: model.RecipientSent, LastEventAt: epoch})
	}
	require.NoError(t, fixture.store.CreateMessage(ctx, org, m))
	var tx ports.Transactor = fixture.store
	if wrap != nil {
		tx = wrap(fixture.store)
	}
	fixture.clk = clock.NewManual(epoch)
	svc, err := tracking.NewService(tracking.ServiceDeps{
		Tx: tx, Codec: fixture.codec, IDs: idgen.New(fixture.clk), Clock: fixture.clk, Logger: slog.New(slog.NewJSONHandler(fixture.logs, nil)),
		Meter: sdkmetric.NewMeterProvider(sdkmetric.WithReader(fixture.reader)).Meter("t"),
	})
	require.NoError(t, err)
	fixture.svc = svc
	return fixture
}

func (fixture *svcFixture) click(t *testing.T, recipient int) string {
	t.Helper()
	tok, err := fixture.codec.Encode(tracking.Token{
		Kind: tracking.KindClick, OrgID: org, MessageID: msg, Recipient: recipient, Link: 4, ExpiresAt: epoch.Add(time.Hour), URL: dest,
	})
	require.NoError(t, err)
	return tok
}

func (fixture *svcFixture) open(t *testing.T) string {
	t.Helper()
	tok, err := fixture.codec.Encode(tracking.Token{Kind: tracking.KindOpen, OrgID: org, MessageID: msg, ExpiresAt: epoch.Add(time.Hour)})
	require.NoError(t, err)
	return tok
}

func (fixture *svcFixture) events(t *testing.T) []model.Event {
	t.Helper()
	p, err := fixture.store.ListMessageEvents(t.Context(), org, msg, model.PageRequest{Size: 100})
	require.NoError(t, err)
	return p.Items
}

// counts flattens every counter to "<metric>/<label values>".
func (fixture *svcFixture) counts(t *testing.T) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, fixture.reader.Collect(t.Context(), &rm))
	out := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, dp := range sum.DataPoints {
				key := m.Name
				var keySb108 strings.Builder
				for _, kv := range dp.Attributes.ToSlice() {
					keySb108.WriteString("/" + kv.Value.AsString())
					assert.Contains(t, []string{"kind", "class", "outcome", "reason"}, string(kv.Key), "no domain or recipient labels")
				}
				key += keySb108.String()
				out[key] += dp.Value
			}
		}
	}
	return out
}

func req(token, ua string) tracking.Request {
	return tracking.Request{Token: token, Host: "links.acme.test", UserAgent: ua}
}

func TestClickRecordsAndReturnsTheBoundURL(t *testing.T) {
	t.Parallel()
	fixture := newSvc(t, nil, nil)
	got, err := fixture.svc.Click(t.Context(), req(fixture.click(t, 1), human))
	require.NoError(t, err)
	assert.Equal(t, dest, got)
	events := fixture.events(t)
	require.Len(t, events, 1)
	assert.Equal(t, model.EventClicked, events[0].Type)
	assert.Equal(t, "bo@example.org", events[0].Recipient, "the recipient comes from the token's position")
	assert.Equal(t, "class=human link=4", events[0].Detail)
	assert.Equal(t, epoch, events[0].OccurredAt)
	assert.Equal(t, int64(1), fixture.counts(t)["concord_tracking_events_total/human/click/recorded"])
	assert.NotContains(t, fixture.logs.String(), "bo@example.org")
}

func TestOpenRecordsAndMarksMachineOpens(t *testing.T) {
	t.Parallel()
	fixture := newSvc(t, nil, nil)
	for _, ua := range []string{human, mpp, scan} {
		require.NoError(t, fixture.svc.Open(t.Context(), req(fixture.open(t), ua)))
	}
	require.NoError(t, fixture.svc.Open(t.Context(), tracking.Request{Token: fixture.open(t), Host: "LINKS.ACME.TEST.:443", UserAgent: human, DeclaredPrefetch: true}))
	details := make([]string, 0, 4)
	for _, e := range fixture.events(t) {
		assert.Equal(t, model.EventOpened, e.Type, "machine opens are recorded, not dropped")
		details = append(details, e.Detail)
	}
	assert.ElementsMatch(t, []string{"class=human", "class=prefetch", "class=likely_bot", "class=prefetch"}, details)
	counts := fixture.counts(t)
	assert.Equal(t, int64(1), counts["concord_tracking_events_total/human/open/recorded"])
	assert.Equal(t, int64(2), counts["concord_tracking_events_total/prefetch/open/recorded"])
}

func TestInvalidTokensAreRefusedAndRecordNothing(t *testing.T) {
	t.Parallel()
	fixture := newSvc(t, nil, nil)
	expired, err := fixture.codec.Encode(tracking.Token{Kind: tracking.KindClick, OrgID: org, MessageID: msg, ExpiresAt: epoch.Add(-time.Hour), URL: dest})
	require.NoError(t, err)
	foreign, err := newCodec(t, secretB).Encode(tracking.Token{Kind: tracking.KindClick, OrgID: org, MessageID: msg, ExpiresAt: epoch.Add(time.Hour), URL: dest})
	require.NoError(t, err)
	tampered := fixture.click(t, 0)
	tampered = tampered[:10] + string(rune('A'+(tampered[10]-'A'+1)%26)) + tampered[11:]
	for name, token := range map[string]string{
		"garbage": "garbage", "empty": "", "expired": expired, "another keyring": foreign, "tampered": tampered, "an open token": fixture.open(t),
	} {
		got, err := fixture.svc.Click(t.Context(), req(token, human))
		require.ErrorIs(t, err, model.ErrNotFound, name)
		assert.Empty(t, got, name+": no destination without a valid token")
	}
	require.ErrorIs(t, fixture.svc.Open(t.Context(), req(fixture.click(t, 0), human)), model.ErrNotFound, "a click token is not an open token")
	assert.Empty(t, fixture.events(t))
	counts := fixture.counts(t)
	assert.Equal(t, int64(4), counts["concord_tracking_token_failures_total/invalid"])
	assert.Equal(t, int64(1), counts["concord_tracking_token_failures_total/expired"])
	assert.Equal(t, int64(2), counts["concord_tracking_token_failures_total/wrong_kind"])
}

func TestTokenExpiresWithTheClock(t *testing.T) {
	t.Parallel()
	fixture := newSvc(t, nil, nil)
	token := fixture.click(t, 0)
	_, err := fixture.svc.Click(t.Context(), req(token, human))
	require.NoError(t, err)
	fixture.clk.Advance(time.Hour)
	_, err = fixture.svc.Click(t.Context(), req(token, human))
	require.ErrorIs(t, err, model.ErrNotFound)
	assert.Len(t, fixture.events(t), 1)
}

func TestTheRequestMustComeToTheMessagesTrackingHost(t *testing.T) {
	t.Parallel()
	fixture := newSvc(t, nil, nil)
	for _, host := range []string{"links.evil.test", "acme.test", "", "links.acme.test.evil.test", "track.acme.test"} {
		_, err := fixture.svc.Click(t.Context(), tracking.Request{Token: fixture.click(t, 0), Host: host, UserAgent: human})
		require.ErrorIs(t, err, model.ErrNotFound, host)
	}
	assert.Empty(t, fixture.events(t))
	assert.Equal(t, int64(5), fixture.counts(t)["concord_tracking_token_failures_total/host_mismatch"])
}

func TestSuspendedDomainStopsTracking(t *testing.T) {
	t.Parallel()
	fixture := newSvc(t, nil, func(d *model.Domain) { d.Status = model.DomainSuspended })
	_, err := fixture.svc.Click(t.Context(), req(fixture.click(t, 0), human))
	require.ErrorIs(t, err, model.ErrNotFound)
	require.ErrorIs(t, fixture.svc.Open(t.Context(), req(fixture.open(t), human)), model.ErrNotFound)
	assert.Empty(t, fixture.events(t))
	assert.Equal(t, int64(2), fixture.counts(t)["concord_tracking_token_failures_total/domain_suspended"])
}

func TestDomainThatTurnedTrackingOffRecordsNothingButStillRedirects(t *testing.T) {
	t.Parallel()
	fixture := newSvc(t, nil, func(d *model.Domain) { d.TrackingEnabled = false })
	got, err := fixture.svc.Click(t.Context(), req(fixture.click(t, 0), human))
	require.NoError(t, err)
	assert.Equal(t, dest, got, "an old link keeps working")
	require.NoError(t, fixture.svc.Open(t.Context(), req(fixture.open(t), human)))
	assert.Empty(t, fixture.events(t))
	assert.Equal(t, int64(2), fixture.counts(t)["concord_tracking_events_total/"+"click/human/domain_off"]+fixture.counts(t)["concord_tracking_events_total/human/open/domain_off"]+1)
}

func TestSuppressedRecipientsProduceNoEventsButTheClickStillRedirects(t *testing.T) {
	t.Parallel()
	for name, stream := range map[string]model.Stream{"marketing": model.StreamMarketing, "all streams": model.StreamAll} {
		fixture := newSvc(t, nil, nil)
		require.NoError(t, fixture.store.AddSuppression(t.Context(), org, model.Suppression{
			ID: model.NewSuppressionID(model.UUID{1}), OrgID: org, Email: "ana@example.org", Reason: model.SuppressUnsubscribed, Stream: stream, CreatedAt: epoch,
		}))
		got, err := fixture.svc.Click(t.Context(), req(fixture.click(t, 0), human))
		require.NoError(t, err, name)
		assert.Equal(t, dest, got, name)
		require.NoError(t, fixture.svc.Open(t.Context(), req(fixture.open(t), human)), name)
		assert.Empty(t, fixture.events(t), name)
		assert.Equal(t, int64(1), fixture.counts(t)["concord_tracking_events_total/human/click/suppressed"], name)

		_, err = fixture.svc.Click(t.Context(), req(fixture.click(t, 1), human))
		require.NoError(t, err, name)
		assert.Len(t, fixture.events(t), 1, name+": another recipient is still tracked")
	}
}

func TestGoneMessageStillRedirectsAnAuthenticToken(t *testing.T) {
	t.Parallel()
	fixture := newSvc(t, nil, nil)
	ghost, err := fixture.codec.Encode(tracking.Token{Kind: tracking.KindClick, OrgID: org, MessageID: "msg_01JE5Z3W3Q8V7K2N4M6P8R0T2G", ExpiresAt: epoch.Add(time.Hour), URL: dest})
	require.NoError(t, err)
	got, err := fixture.svc.Click(t.Context(), req(ghost, human))
	require.NoError(t, err)
	assert.Equal(t, dest, got)
	require.NoError(t, fixture.svc.Open(t.Context(), req(func() string {
		tok, err := fixture.codec.Encode(tracking.Token{Kind: tracking.KindOpen, OrgID: org, MessageID: "msg_01JE5Z3W3Q8V7K2N4M6P8R0T2G", ExpiresAt: epoch.Add(time.Hour)})
		require.NoError(t, err)
		return tok
	}(), human)))
	assert.Empty(t, fixture.events(t))
	counts := fixture.counts(t)
	assert.Equal(t, int64(1), counts["concord_tracking_events_total/human/click/message_gone"])
	assert.Equal(t, int64(1), counts["concord_tracking_events_total/human/open/message_gone"])

	// A recipient position past the message's recipients records nothing.
	far := fixture.click(t, 9)
	_, err = fixture.svc.Click(t.Context(), req(far, human))
	require.NoError(t, err)
	assert.Empty(t, fixture.events(t))
}

func TestAnotherTenantsTokenNeverWritesIntoThisTenant(t *testing.T) {
	t.Parallel()
	fixture := newSvc(t, nil, nil)
	cross, err := fixture.codec.Encode(tracking.Token{Kind: tracking.KindClick, OrgID: orgB, MessageID: msg, ExpiresAt: epoch.Add(time.Hour), URL: dest})
	require.NoError(t, err)
	_, err = fixture.svc.Click(t.Context(), req(cross, human))
	require.NoError(t, err)
	assert.Empty(t, fixture.events(t), "the message of org A is invisible in org B's transaction")
}

type failingTx struct{}

func (failingTx) InTenantTx(context.Context, model.OrgID, func(context.Context, ports.Stores) error) error {
	return model.ErrUnavailable
}

func TestStoreFailureIsRetryableAndNeverRedirects(t *testing.T) {
	t.Parallel()
	fixture := newSvc(t, func(*memory.Store) ports.Transactor { return failingTx{} }, nil)
	got, err := fixture.svc.Click(t.Context(), req(fixture.click(t, 0), human))
	require.ErrorIs(t, err, model.ErrUnavailable)
	require.NotErrorIs(t, err, model.ErrNotFound)
	assert.Empty(t, got)
	require.ErrorIs(t, fixture.svc.Open(t.Context(), req(fixture.open(t), human)), model.ErrUnavailable)
	assert.Equal(t, int64(1), fixture.counts(t)["concord_tracking_events_total/human/click/error"])
}

func TestNewServiceRequiresItsDependencies(t *testing.T) {
	t.Parallel()
	_, err := tracking.NewService(tracking.ServiceDeps{})
	require.Error(t, err)
}

func TestEventDetail(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "class=human", tracking.EventDetail(tracking.ClassHuman, tracking.KindOpen, 0))
	assert.Equal(t, "class=likely_bot link=12", tracking.EventDetail(tracking.ClassLikelyBot, tracking.KindClick, 12))
	assert.Equal(t, "links.acme.test", tracking.Host("acme.test"))
}
