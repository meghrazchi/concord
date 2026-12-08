package model_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestBodyPurgeDue(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	ago := func(d int) time.Time { return now.Add(-time.Duration(d) * day) }
	cases := map[string]struct {
		stream  model.Stream
		created time.Time
		txDays  int
		pending bool
		want    bool
	}{
		"tx inside retention":            {model.StreamTransactional, ago(29), 30, false, false},
		"tx at retention":                {model.StreamTransactional, ago(30), 30, false, true},
		"tx past retention but waiting":  {model.StreamTransactional, ago(60), 30, true, false},
		"tx waiting at the ceiling":      {model.StreamTransactional, ago(90), 30, true, true},
		"tx waiting just below ceiling":  {model.StreamTransactional, ago(90).Add(time.Second), 30, true, false},
		"tx zero days":                   {model.StreamTransactional, now, 0, false, true},
		"tx zero days in the future":     {model.StreamTransactional, now.Add(time.Second), 0, false, false},
		"tx days above the ceiling":      {model.StreamTransactional, ago(90), 365, false, true},
		"tx negative days count as zero": {model.StreamTransactional, now, -5, false, true},
		"marketing ignores tx days":      {model.StreamMarketing, ago(89), 0, false, false},
		"marketing at 90 days":           {model.StreamMarketing, ago(90), 0, false, true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, c.want, model.BodyPurgeDue(c.stream, c.created, now, c.txDays, c.pending))
		})
	}
}

func TestTxBodyPurgeDaysBounds(t *testing.T) {
	t.Parallel()
	assert.True(t, model.ValidTxBodyPurgeDays(0))
	assert.True(t, model.ValidTxBodyPurgeDays(model.DefaultTxBodyPurgeDays))
	assert.True(t, model.ValidTxBodyPurgeDays(model.MaxBodyRetentionDays))
	assert.False(t, model.ValidTxBodyPurgeDays(-1))
	assert.False(t, model.ValidTxBodyPurgeDays(model.MaxBodyRetentionDays+1))
	assert.Equal(t, model.MaxBodyRetentionDays, model.BodyRetentionDays(model.StreamMarketing, 7))
	assert.Equal(t, 7, model.BodyRetentionDays(model.StreamTransactional, 7))
}

func TestRecipientStatusPending(t *testing.T) {
	t.Parallel()
	for _, s := range model.RecipientStatuses() {
		assert.Equal(t, s == model.RecipientQueued || s == model.RecipientDeferred, s.Pending(), s)
	}
}
