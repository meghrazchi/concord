package memory_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/billing/billingtest"
	"github.com/meghrazchi/concord/internal/billing/memory"
)

func TestContract(t *testing.T) {
	t.Parallel()
	p := memory.New()
	billingtest.Run(t, p, func() []string {
		keys := make([]string, 0, 4)
		for _, r := range p.Reported() {
			keys = append(keys, r.IdempotencyKey)
		}
		return keys
	})
}

func TestNoWebhooks(t *testing.T) {
	t.Parallel()
	_, err := memory.New().HandleWebhook(context.Background(), nil, nil)
	assert.ErrorIs(t, err, billing.ErrUnsupported)
}
