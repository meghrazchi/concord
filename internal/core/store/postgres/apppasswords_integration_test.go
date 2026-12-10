//go:build integration

package postgres

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// TestAppPasswordCapHoldsUnderConcurrentCreates runs more creates than the
// cap allows at once, each the way the use case does (lock, count, insert in
// one transaction): exactly the cap succeeds.
func TestAppPasswordCapHoldsUnderConcurrentCreates(t *testing.T) {
	t.Parallel()
	store, _ := newStore(t)
	org, _, _ := seedTenant(t, store)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	dom := model.Domain{ID: model.NewDomainID(uuid7(t)), OrgID: org, Name: "cap.example", Status: model.DomainActive, CreatedAt: now}
	require.NoError(t, store.Stores().Domains.CreateDomain(ctx, org, dom))
	require.NoError(t, store.Stores().Inbox.PutInboundSettings(ctx, org, model.InboundSettings{
		OrgID: org, DomainID: dom.ID, Enabled: true, Shard: model.DefaultShard, UpdatedAt: now,
	}))
	mailbox := model.Mailbox{
		ID: model.NewMailboxID(uuid7(t)), OrgID: org, DomainID: dom.ID, LocalPart: "ana", QuotaBytes: model.DefaultMailboxQuota,
		Active: true, Status: model.MailboxProvisioning, CreatedAt: now, UpdatedAt: now,
	}
	require.NoError(t, store.Stores().Inbox.CreateMailbox(ctx, org, mailbox))

	const attempts = model.MaxAppPasswordsPerMailbox + 10
	var refused atomic.Int32
	var wg sync.WaitGroup
	for i := range attempts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			keyID := strings.Repeat(string(rune('a'+i%26)), 4) + strings.Repeat(string(rune('a'+i/26)), 4)
			assert.NoError(t, store.InTenantTx(ctx, org, func(ctx context.Context, tx ports.Stores) error {
				if err := tx.Inbox.LockMailboxAppPasswords(ctx, org, mailbox.ID); err != nil {
					return err
				}
				n, err := tx.Inbox.CountActiveAppPasswords(ctx, org, mailbox.ID)
				if err != nil || n >= model.MaxAppPasswordsPerMailbox {
					refused.Add(1)
					return err
				}
				return tx.Inbox.CreateAppPassword(ctx, org, model.AppPassword{
					ID: model.NewAppPasswordID(uuid7(t)), OrgID: org, MailboxID: mailbox.ID, Label: "device", KeyID: keyID,
					SecretHash: "$argon2id$v=19$m=19456,t=2,p=1$c2FsdHNhbHRzYWx0$aGFzaGhhc2g", CreatedAt: now,
				})
			}))
		}()
	}
	wg.Wait()
	active, err := store.Stores().Inbox.CountActiveAppPasswords(ctx, org, mailbox.ID)
	require.NoError(t, err)
	assert.Equal(t, model.MaxAppPasswordsPerMailbox, active, "the cap is hard under concurrency")
	assert.EqualValues(t, 10, refused.Load())

	err = store.Stores().Inbox.LockMailboxAppPasswords(ctx, org, model.NewMailboxID(uuid7(t)))
	require.ErrorIs(t, err, model.ErrNotFound)
}
