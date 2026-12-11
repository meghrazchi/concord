package nats

import (
	"testing"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

const (
	grantID  = model.OAuthGrantID("ogr_01JE5Z3W3Q8V7K2N4M6P8R0T2V")
	clientID = model.OAuthClientID("ocl_01JE5Z3W3Q8V7K2N4M6P8R0T2V")
)

func TestOAuthPublishReachesEverySubscriberAndOnlyOnItsSubject(t *testing.T) {
	t.Parallel()
	bus, _ := newBus(t, Config{})
	oauthBus := bus.OAuth()
	received := make(chan model.OAuthInvalidation, 8)
	credentials := make(chan model.CredentialInvalidation, 8)
	sub, err := oauthBus.Subscribe(t.Context(), func(inv model.OAuthInvalidation) { received <- inv }, func(bool) {})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sub.Close()) })
	credentialSub, err := bus.Subscribe(t.Context(), func(inv model.CredentialInvalidation) { credentials <- inv }, func(bool) {})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, credentialSub.Close()) })

	want := []model.OAuthInvalidation{
		{Scope: model.OAuthInvalidateGrant, GrantID: grantID},
		{Scope: model.OAuthInvalidateClient, ClientID: clientID},
		{Scope: model.OAuthInvalidateOrg, OrgID: orgID},
	}
	for _, inv := range want {
		require.NoError(t, oauthBus.Publish(t.Context(), inv))
	}
	var got []model.OAuthInvalidation
	for range want {
		select {
		case inv := <-received:
			got = append(got, inv)
		case <-time.After(5 * time.Second):
			t.Fatal("invalidation not delivered")
		}
	}
	assert.Equal(t, want, got)
	assert.Empty(t, credentials, "a credential subscriber never sees an OAuth message")
}

func TestOAuthPublishRejectsAnInvalidMessage(t *testing.T) {
	t.Parallel()
	bus, _ := newBus(t, Config{})
	require.ErrorIs(t, bus.OAuth().Publish(t.Context(), model.OAuthInvalidation{}), model.ErrInvalid)
}

func TestOAuthMessagesCarryOnlyOpaqueIDs(t *testing.T) {
	t.Parallel()
	bus, conn := newBus(t, Config{})
	raw := make(chan []byte, 1)
	sub, err := conn.Subscribe(OAuthSubject, func(m *natsgo.Msg) { raw <- m.Data })
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	require.NoError(t, conn.Flush())

	require.NoError(t, bus.OAuth().Publish(t.Context(), model.OAuthInvalidation{Scope: model.OAuthInvalidateGrant, GrantID: grantID}))
	select {
	case body := <-raw:
		assert.JSONEq(t, `{"scope":"grant","grant_id":"`+string(grantID)+`"}`, string(body))
	case <-time.After(5 * time.Second):
		t.Fatal("no message")
	}
}

// TestOAuthUndecodableAndUnknownMessagesNeverLookValid covers a body that is
// not JSON and a scope from a newer release: the handler gets a message that
// fails Validate, so the subscriber counts and drops it.
func TestOAuthUndecodableAndUnknownMessagesNeverLookValid(t *testing.T) {
	t.Parallel()
	bus, conn := newBus(t, Config{})
	received := make(chan model.OAuthInvalidation, 2)
	sub, err := bus.OAuth().Subscribe(t.Context(), func(inv model.OAuthInvalidation) { received <- inv }, func(bool) {})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sub.Close()) })

	require.NoError(t, conn.Publish(OAuthSubject, []byte("not json")))
	require.NoError(t, conn.Publish(OAuthSubject, []byte(`{"scope":"device","org_id":"`+string(orgID)+`","extra":1}`)))
	for range 2 {
		select {
		case inv := <-received:
			require.Error(t, inv.Validate())
		case <-time.After(5 * time.Second):
			t.Fatal("no message")
		}
	}
}

func TestOAuthPublishAndSubscribeFailWhenTheConnectionIsClosed(t *testing.T) {
	t.Parallel()
	bus, conn := newBus(t, Config{})
	conn.Close()
	require.ErrorIs(t, bus.OAuth().Publish(t.Context(), model.OAuthInvalidation{Scope: model.OAuthInvalidateOrg, OrgID: orgID}), model.ErrUnavailable)
	_, err := bus.OAuth().Subscribe(t.Context(), func(model.OAuthInvalidation) {}, func(bool) {})
	require.ErrorIs(t, err, model.ErrUnavailable)
}
