//go:build integration

package stalwart_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox/mailstore"
	"github.com/meghrazchi/concord/internal/inbox/mailstore/mailstoretest"
	"github.com/meghrazchi/concord/internal/inbox/mailstore/stalwart"
)

// TestLiveStalwart runs the driver contract against a real Stalwart 0.11
// (the version deploy/compose/compose.inbox.yaml pins), started by hand:
//
//	CONCORD_TEST_STALWART_URL=http://127.0.0.1:8084 \
//	CONCORD_TEST_STALWART_SECRET=<fallback admin secret> \
//	go test -tags integration -run TestLiveStalwart ./internal/inbox/mailstore/stalwart/
//
// The server must be empty: the suite expects to see only its own
// principals. Unmanaged principals are covered by the fake.
func TestLiveStalwart(t *testing.T) { //nolint:paralleltest,tparallel // ordered steps against one shared server
	url, secret := os.Getenv("CONCORD_TEST_STALWART_URL"), os.Getenv("CONCORD_TEST_STALWART_SECRET")
	if url == "" {
		t.Skip("CONCORD_TEST_STALWART_URL is not set")
	}
	store, err := stalwart.New(stalwart.Config{URL: url, User: "admin", Secret: secret})
	require.NoError(t, err)
	setup := func(t *testing.T) (mailstore.Store, func(mailstore.Principal)) {
		t.Helper()
		return store, func(mailstore.Principal) { t.Skip("unmanaged principals are covered by the fake") }
	}
	// Sequential: the subtests share one server.
	t.Run("lifecycle", func(t *testing.T) { mailstoretest.Lifecycle(t, setup) }) //nolint:paralleltest // shared server
	// Stalwart refuses an address on a domain it does not have (the
	// reconciler creates domains first).
	t.Run("conflicts", func(t *testing.T) { //nolint:paralleltest // shared server
		dom := mailstore.Principal{Kind: mailstore.KindDomain, Name: "x.test", Ref: "dom_x"}
		require.NoError(t, store.Create(t.Context(), dom))
		mailstoretest.Conflicts(t, setup)
	})
}
