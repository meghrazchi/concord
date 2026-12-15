package contact_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/contact"
	"github.com/meghrazchi/concord/internal/core/model"
)

func TestMoveForSuppression(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		reason     model.SuppressionReason
		stream     model.Stream
		wantStatus model.ContactStatus
	}{
		{"hard bounce on every stream", model.SuppressHardBounce, model.StreamAll, model.ContactBounced},
		{"complaint on marketing", model.SuppressComplaint, model.StreamMarketing, model.ContactComplained},
		{"unsubscribe on marketing", model.SuppressUnsubscribed, model.StreamMarketing, model.ContactUnsubscribed},
		{"manual on marketing", model.SuppressManual, model.StreamMarketing, model.ContactUnsubscribed},
		{"complaint on transactional alone says nothing about marketing consent", model.SuppressComplaint, model.StreamTransactional, model.ContactSubscribed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fix := newFixture(t)
			stored, err := fix.svc.UpsertContact(t.Context(), fix.adminA, upsertInput("ada@example.com", model.ProvenanceKnown))
			require.NoError(t, err)
			require.Equal(t, model.ContactSubscribed, stored.Contact.Status)

			require.NoError(t, contact.MoveForSuppression(t.Context(), fix.stores.Contacts, &model.Suppression{
				OrgID: fix.orgA, Email: "ada@example.com", Reason: tt.reason, Stream: tt.stream, CreatedAt: epoch.Add(time.Minute),
			}))

			got, err := fix.svc.GetContact(t.Context(), fix.adminA, stored.Contact.ID)
			require.NoError(t, err)
			assert.Equal(t, tt.wantStatus, got.Status)
		})
	}
}

func TestMoveForSuppressionIgnoresUnknownAddressesAndNilStore(t *testing.T) {
	t.Parallel()
	fix := newFixture(t)
	require.NoError(t, contact.MoveForSuppression(t.Context(), fix.stores.Contacts, &model.Suppression{OrgID: fix.orgA, Email: "nobody@example.com", Reason: model.SuppressHardBounce, Stream: model.StreamAll, CreatedAt: epoch}))
	require.NoError(t, contact.MoveForSuppression(t.Context(), nil, &model.Suppression{OrgID: fix.orgA, Email: "x@example.com", Reason: model.SuppressHardBounce, Stream: model.StreamAll}))
}

// TestEverySuppressionWriterMovesTheContact is the guard of the class "a path
// adds a suppression but forgets the contact": every non-test source file of
// the core that writes a suppression must also call contact.MoveForSuppression
// (store drivers implement the port and are exempt). Add a new path to the
// walk's expectations by calling the helper, not by extending the exemptions.
func TestEverySuppressionWriterMovesTheContact(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..", "..", "internal", "core")
	// The store drivers implement the port. The contact package itself only
	// adds a suppression while erasing the contact, which deletes it.
	exempt := []string{
		filepath.Join("internal", "core", "store"), filepath.Join("internal", "core", "ports"), filepath.Join("internal", "core", "contact"),
	}
	var writers []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		for _, skipped := range exempt {
			if strings.Contains(path, skipped) {
				return nil
			}
		}
		source, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if strings.Contains(string(source), ".AddSuppression(") {
			writers = append(writers, path)
			assert.Contains(t, string(source), "contact.MoveForSuppression(",
				"%s adds suppressions and must move the contact of the address (contact.MoveForSuppression)", path)
		}
		return nil
	})
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(writers), 4, "the walk found the known suppression writers (delivery, deliveryresult, unsubscribe, suppression)")
}
