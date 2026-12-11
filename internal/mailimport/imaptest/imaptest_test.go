package imaptest_test

import (
	"strconv"
	"testing"

	"github.com/meghrazchi/concord/internal/mailimport/imaptest"
)

// TestServerStoppedRightAfterStartIsRaceFree stops servers the moment they
// start, before Serve has had time to run. go-imap's Close races with a
// Serve that has not reached its WaitGroup yet, so under -race this fails
// if the helper ever closes the server before Serve has returned.
func TestServerStoppedRightAfterStartIsRaceFree(t *testing.T) {
	t.Parallel()
	for attempt := range 50 {
		t.Run(strconv.Itoa(attempt), func(t *testing.T) {
			t.Parallel()
			server := imaptest.Start(t, imaptest.Options{Username: "user", Password: "secret"})
			if server.Address == "" {
				t.Fatal("the server has no address")
			}
		})
	}
}
