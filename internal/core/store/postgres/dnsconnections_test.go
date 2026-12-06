package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

// dnsConnectionCalls runs every ports.DNSConnectionStore method once (see
// calls).
func dnsConnectionCalls(ctx context.Context, st ports.Stores, f *fixture, errs map[string]error) {
	c := st.DNSConnections
	errs["create dns connection"] = c.CreateDNSConnection(ctx, f.org, f.dnc)
	_, errs["get dns connection"] = c.GetDNSConnection(ctx, f.org, f.dom.ID)
	_, errs["list dns connections"] = c.ListDNSConnections(ctx, f.org, model.PageRequest{})
	_, errs["update dns connection"] = c.UpdateDNSConnectionState(ctx, f.org, f.dnc.ID, model.DNSConnectionState{
		Status: model.DNSConnectionFailing, LastErrorCode: model.DNSErrAuth, AppliedAt: f.now, At: f.now,
	})
	errs["acquire dns apply lease"] = c.AcquireDNSApplyLease(ctx, f.org, f.dom.ID, "holder", f.now, time.Minute)
	errs["release dns apply lease"] = c.ReleaseDNSApplyLease(ctx, f.org, f.dom.ID, "holder")
	errs["delete dns connection"] = c.DeleteDNSConnection(ctx, f.org, f.dom.ID)
}

func TestDNSConnectionValidationNeedsNoDatabase(t *testing.T) {
	t.Parallel()
	st := offlineStore(t).Stores().DNSConnections
	f := newFixture(t)
	ctx := t.Context()

	bad := f.dnc
	bad.Provider = "Bad Name"
	require.ErrorIs(t, st.CreateDNSConnection(ctx, f.org, bad), model.ErrInvalid)
	bad = f.dnc
	bad.DomainID = "dom_bad"
	require.ErrorIs(t, st.CreateDNSConnection(ctx, f.org, bad), model.ErrInvalid)
	bad = f.dnc
	bad.ID = "dnc_bad"
	require.ErrorIs(t, st.CreateDNSConnection(ctx, f.org, bad), model.ErrInvalid)

	_, err := st.GetDNSConnection(ctx, f.org, "dom_bad")
	require.ErrorIs(t, err, model.ErrNotFound, "a malformed id matches nothing")
	_, err = st.UpdateDNSConnectionState(ctx, f.org, f.dnc.ID, model.DNSConnectionState{Status: "x", At: f.now})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = st.UpdateDNSConnectionState(ctx, f.org, "dnc_bad", model.DNSConnectionState{Status: model.DNSConnectionActive, At: f.now})
	require.ErrorIs(t, err, model.ErrNotFound)
	require.ErrorIs(t, st.DeleteDNSConnection(ctx, f.org, "dom_bad"), model.ErrNotFound)
	require.ErrorIs(t, st.AcquireDNSApplyLease(ctx, f.org, f.dom.ID, "", f.now, time.Minute), model.ErrInvalid)
	require.ErrorIs(t, st.AcquireDNSApplyLease(ctx, f.org, f.dom.ID, "h", f.now, 0), model.ErrInvalid)
	require.ErrorIs(t, st.AcquireDNSApplyLease(ctx, f.org, "dom_bad", "h", f.now, time.Minute), model.ErrNotFound)
	require.NoError(t, st.ReleaseDNSApplyLease(ctx, f.org, "dom_bad", "h"), "a malformed id holds no lease")
	require.Error(t, st.ReleaseDNSApplyLease(ctx, "org_bad", f.dom.ID, "h"))
	_, err = st.ListDNSConnections(ctx, "org_bad", model.PageRequest{})
	require.Error(t, err)
	_, err = st.ListDNSConnections(ctx, f.org, model.PageRequest{Cursor: "!!"})
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestDNSConnectionRowConversion(t *testing.T) {
	t.Parallel()
	id, org, dom := uuid.New(), uuid.New(), uuid.New()
	local := time.Date(2026, 1, 2, 3, 4, 5, 6000, time.FixedZone("x", 7200))
	c := toDNSConnection(&storedb.DnsProviderConnection{
		ID: id, OrgID: org, DomainID: dom, Provider: "hetzner", ZoneName: "acme.com", CredentialsEnc: []byte{1},
		Status: "failing", LastErrorCode: nullString("auth_failed"), LastAppliedAt: &local, CreatedAt: local, UpdatedAt: local,
	})
	assert.Equal(t, model.NewDNSConnectionID(model.UUID(id)), c.ID)
	assert.Equal(t, model.NewDomainID(model.UUID(dom)), c.DomainID)
	assert.Equal(t, model.DNSConnectionFailing, c.Status)
	assert.Equal(t, model.DNSErrAuth, c.LastErrorCode)
	assert.Equal(t, time.UTC, c.CreatedAt.Location())
	assert.True(t, local.Equal(c.LastAppliedAt))
	assert.Empty(t, toDNSConnection(&storedb.DnsProviderConnection{}).LastErrorCode)
}
