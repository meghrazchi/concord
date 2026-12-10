package mailread_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox/mailread"
)

var now = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func TestMemoryPagesOldestFirstAndHonorsTheCutoff(t *testing.T) {
	t.Parallel()
	reader := mailread.NewMemory()
	reader.Add("ana@a.test",
		mailread.Message{Raw: []byte("1"), ReceivedAt: now.Add(-3 * time.Hour)},
		mailread.Message{Raw: []byte("2"), ReceivedAt: now.Add(-2 * time.Hour)},
		mailread.Message{Raw: []byte("3"), ReceivedAt: now.Add(-time.Hour)},
		mailread.Message{Raw: []byte("new"), ReceivedAt: now.Add(time.Hour)},
	)
	first, err := reader.ReadMailbox(t.Context(), "ana@a.test", now, "", 2)
	require.NoError(t, err)
	require.Len(t, first.Messages, 2)
	assert.Equal(t, "1", string(first.Messages[0].Raw))
	require.NotEmpty(t, first.Next)

	second, err := reader.ReadMailbox(t.Context(), "ana@a.test", now, first.Next, 2)
	require.NoError(t, err)
	require.Len(t, second.Messages, 1, "the message received after the cutoff is not read")
	assert.Empty(t, second.Next)
}

func TestMemoryErrors(t *testing.T) {
	t.Parallel()
	reader := mailread.NewMemory()
	reader.Add("ana@a.test")
	_, err := reader.ReadMailbox(t.Context(), "nobody@a.test", now, "", 1)
	require.ErrorIs(t, err, mailread.ErrNotFound)
	_, err = reader.ReadMailbox(t.Context(), "ana@a.test", now, "x", 1)
	require.ErrorIs(t, err, mailread.ErrUnavailable, "a malformed cursor")
	_, err = reader.ReadMailbox(t.Context(), "ana@a.test", now, "-1", 1)
	require.ErrorIs(t, err, mailread.ErrUnavailable)

	reader.Fail = func(string) error { return mailread.ErrUnavailable }
	_, err = reader.ReadMailbox(t.Context(), "ana@a.test", now, "", 1)
	require.ErrorIs(t, err, mailread.ErrUnavailable)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = reader.ReadMailbox(ctx, "ana@a.test", now, "", 1)
	require.ErrorIs(t, err, mailread.ErrUnavailable)
}
