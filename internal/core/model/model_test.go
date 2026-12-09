package model

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidationError(t *testing.T) {
	t.Parallel()
	err := fmt.Errorf("wrap: %w", Invalid("to[2]", "bad address"))
	require.ErrorIs(t, err, ErrInvalid)
	require.NotErrorIs(t, err, ErrNotFound)
	var ve *ValidationError
	require.ErrorAs(t, err, &ve)
	assert.Equal(t, "to[2]", ve.Field)
	assert.Equal(t, "wrap: invalid to[2]: bad address", err.Error())
}

func TestScopes(t *testing.T) {
	t.Parallel()
	for _, s := range AllScopes() {
		assert.True(t, s.Valid(), s)
		assert.Contains(t, string(s), ":")
	}
	assert.False(t, Scope("send:all").Valid())
	all := AllScopes()
	all[0] = "mutated"
	assert.Equal(t, ScopeMailSearch, AllScopes()[0])

	got, err := ParseScopes([]string{"send:tx", "dns:read", "send:tx"})
	require.NoError(t, err)
	assert.Equal(t, []Scope{ScopeSendTx, ScopeDNSRead}, got)
	_, err = ParseScopes([]string{"send:tx", strings.Repeat("x", 100)})
	require.ErrorIs(t, err, ErrInvalid)
	assert.Contains(t, err.Error(), "...")
	_, err = ParseScopes([]string{"nope"})
	require.ErrorContains(t, err, `"nope"`)

	assert.Equal(t, ScopeSendTx, StreamScope(StreamTransactional))
	assert.Equal(t, ScopeSendTx, StreamScope(StreamAll))
	assert.Equal(t, ScopeSendMkt, StreamScope(StreamMarketing))
}

func TestPrincipal(t *testing.T) {
	t.Parallel()
	credential := Credential{
		ID: "key_1", OrgID: "org_1", Kind: CredentialMCP, Scopes: []Scope{ScopeSendTx, ScopeDNSRead},
		DomainID: "dom_1", AllowedFrom: "a@b.example",
	}
	principal := credential.Principal()
	assert.Equal(t, OrgID("org_1"), principal.OrgID)
	assert.Equal(t, CredentialID("key_1"), principal.CredentialID)
	assert.Equal(t, CredentialMCP, principal.Kind)
	assert.Equal(t, DomainID("dom_1"), principal.DomainID)
	assert.Equal(t, "a@b.example", principal.AllowedFrom)
	assert.True(t, principal.HasScope(ScopeSendTx))
	assert.False(t, principal.HasScope(ScopeSendMkt))
	assert.True(t, principal.HasAllScopes(ScopeSendTx, ScopeDNSRead))
	assert.False(t, principal.HasAllScopes(ScopeSendTx, ScopeSendMkt))
	assert.True(t, principal.HasAllScopes())

	principal.Scopes[0] = ScopeSendMkt
	assert.Equal(t, ScopeSendTx, credential.Scopes[0], "principal scopes are a copy")

	assert.False(t, credential.Revoked())
	credential.RevokedAt = time.Unix(1, 0)
	assert.True(t, credential.Revoked())
}

func TestEnumsValid(t *testing.T) {
	t.Parallel()
	for _, k := range []CredentialKind{CredentialLive, CredentialTest, CredentialSMTP, CredentialMCP} {
		assert.True(t, k.Valid())
	}
	assert.False(t, CredentialKind("rest_api").Valid())
	for _, tt := range []TrustTier{TrustProbation, TrustVerified, TrustEnterpriseDedicated, TrustSuspended} {
		assert.True(t, tt.Valid())
	}
	assert.False(t, TrustTier("gold").Valid())
	for _, s := range []DomainStatus{DomainPending, DomainActive, DomainDegradedDNS, DomainPaused, DomainSuspended} {
		assert.True(t, s.Valid())
	}
	assert.False(t, DomainStatus("verified").Valid())
	assert.True(t, DomainActive.CanSend())
	assert.True(t, DomainDegradedDNS.CanSend())
	assert.False(t, DomainPending.CanSend())
	assert.False(t, DomainPaused.CanSend())
	for _, r := range []SuppressionReason{SuppressHardBounce, SuppressComplaint, SuppressUnsubscribed, SuppressVirusSender, SuppressManual} {
		assert.True(t, r.Valid())
	}
	assert.False(t, SuppressionReason("x").Valid())
	assert.True(t, StreamTransactional.Valid())
	assert.True(t, StreamMarketing.Valid())
	assert.False(t, StreamAll.Valid())
	for _, s := range []RecipientStatus{RecipientQueued, RecipientSent, RecipientDelivered, RecipientDeferred, RecipientBounced, RecipientComplained, RecipientSuppressed, RecipientRejected} {
		assert.True(t, s.Valid())
	}
	assert.False(t, RecipientStatus("lost").Valid())
}

func TestEventRecipientStatus(t *testing.T) {
	t.Parallel()
	cases := map[EventType]RecipientStatus{
		EventQueued: RecipientQueued, EventSent: RecipientSent, EventDelivered: RecipientDelivered,
		EventDeferred: RecipientDeferred, EventBounced: RecipientBounced, EventComplained: RecipientComplained,
		EventRejected: RecipientRejected, EventSuppressed: RecipientSuppressed,
	}
	for e, want := range cases {
		got, ok := e.RecipientStatus()
		assert.True(t, ok, e)
		assert.Equal(t, want, got, e)
	}
	for _, e := range []EventType{EventOpened, EventClicked, EventUnsubscribed, "x"} {
		_, ok := e.RecipientStatus()
		assert.False(t, ok, e)
	}
}

func TestPageRequestLimit(t *testing.T) {
	t.Parallel()
	assert.Equal(t, DefaultPageSize, PageRequest{}.Limit())
	assert.Equal(t, DefaultPageSize, PageRequest{Size: -3}.Limit())
	assert.Equal(t, 7, PageRequest{Size: 7}.Limit())
	assert.Equal(t, MaxPageSize, PageRequest{Size: 100}.Limit())
	assert.Equal(t, MaxPageSize, PageRequest{Size: 1000}.Limit())
}

func TestIdempotency(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	r := IdempotencyRecord{ExpiresAt: now.Add(time.Second)}
	assert.False(t, r.Expired(now))
	assert.True(t, r.Expired(now.Add(time.Second)))

	res := IdempotencyRecord{OrgID: "org_a", Operation: "SendMessage", Key: "k", RequestHash: RequestHash{1}, CreatedAt: now}
	same := res
	same.CreatedAt = now.In(time.FixedZone("x", 3600))
	same.State, same.ExpiresAt, same.Response = IdempotencyCompleted, now.Add(time.Hour), []byte("r")
	assert.True(t, res.SameReservation(same), "state, expiry, response and time zone do not matter")
	for _, mutate := range []func(*IdempotencyRecord){
		func(r *IdempotencyRecord) { r.OrgID = "org_b" },
		func(r *IdempotencyRecord) { r.Operation = "CreateDomain" },
		func(r *IdempotencyRecord) { r.Key = "k2" },
		func(r *IdempotencyRecord) { r.RequestHash = RequestHash{2} },
		func(r *IdempotencyRecord) { r.CreatedAt = now.Add(time.Nanosecond) },
	} {
		other := res
		mutate(&other)
		assert.False(t, res.SameReservation(other))
	}

	require.NoError(t, ValidateIdempotencyKey("order-1042-receipt"))
	require.NoError(t, ValidateIdempotencyKey(strings.Repeat("k", 255)))
	for _, bad := range []string{"", strings.Repeat("k", 256), "has space", "tab\t", "é", "nul\x00"} {
		require.ErrorIs(t, ValidateIdempotencyKey(bad), ErrInvalid, bad)
	}
}

func TestErrorsAreDistinct(t *testing.T) {
	t.Parallel()
	all := []error{ErrNotFound, ErrConflict, ErrInvalid, ErrIdempotencyConflict, ErrUnauthenticated, ErrPermissionDenied, ErrUnavailable}
	for i, a := range all {
		for j, b := range all {
			assert.Equal(t, i == j, errors.Is(a, b))
		}
	}
}

func TestRecipientStatusReplaces(t *testing.T) {
	t.Parallel()
	for _, s := range RecipientStatuses() {
		assert.True(t, s.Valid())
		assert.True(t, s.Replaces(s), s)
		assert.True(t, s.Replaces(RecipientQueued), s)
	}
	assert.True(t, RecipientSent.Replaces(RecipientDeferred))
	assert.True(t, RecipientDeferred.Replaces(RecipientQueued))
	assert.True(t, RecipientDelivered.Replaces(RecipientSent))
	assert.True(t, RecipientComplained.Replaces(RecipientDelivered))
	assert.True(t, RecipientBounced.Replaces(RecipientDelivered))
	assert.False(t, RecipientSent.Replaces(RecipientDelivered))
	assert.False(t, RecipientSent.Replaces(RecipientBounced))
	assert.False(t, RecipientDeferred.Replaces(RecipientSent))
	assert.True(t, RecipientQueued.Replaces(RecipientDeferred), "same stage: the later event wins")
	assert.False(t, RecipientDeferred.Replaces(RecipientComplained))
}

func TestPrincipalActorID(t *testing.T) {
	t.Parallel()
	key := Principal{CredentialID: "key_01JE5Z3W3Q8V7K2N4M6P8R0T2A"}
	assert.Equal(t, "key_01JE5Z3W3Q8V7K2N4M6P8R0T2A", key.ActorID())
	oauth := Principal{Kind: CredentialMCP, GrantID: "ogr_01JE5Z3W3Q8V7K2N4M6P8R0T2A", UserID: "usr_01JE5Z3W3Q8V7K2N4M6P8R0T2A"}
	assert.Equal(t, "ogr_01JE5Z3W3Q8V7K2N4M6P8R0T2A", oauth.ActorID())
	assert.Empty(t, Principal{}.ActorID())
}
