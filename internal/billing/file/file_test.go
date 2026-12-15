package file_test

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/billing/billingtest"
	"github.com/meghrazchi/concord/internal/billing/file"
)

func readKeys(t *testing.T, path string) []string {
	t.Helper()
	in, err := os.Open(path)
	require.NoError(t, err)
	defer func() { _ = in.Close() }()
	var lines []string
	scanner := bufio.NewScanner(in)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	return lines
}

func TestContract(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	p, err := file.Open(path, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	billingtest.Run(t, p, func() []string {
		keys := make([]string, 0, 4)
		for _, l := range readKeys(t, path) {
			var decoded struct {
				Key string `json:"idempotency_key"`
			}
			require.NoError(t, json.Unmarshal([]byte(l), &decoded))
			keys = append(keys, decoded.Key)
		}
		return keys
	})
}

func TestReopenDoesNotRepeatAKey(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	record := billing.UsageRecord{
		IdempotencyKey: "k1", CustomerRef: "c", Day: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		Metric: billing.MetricRecipientsAccepted, Quantity: 5, Revision: 1,
	}
	for range 2 {
		p, err := file.Open(path, nil)
		require.NoError(t, err)
		require.NoError(t, p.ReportUsage(context.Background(), record))
		require.NoError(t, p.Close())
	}
	assert.Len(t, readKeys(t, path), 1)
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestOpenRejectsACorruptFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "usage.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("not json\n"), 0o600))
	_, err := file.Open(path, nil)
	require.Error(t, err)
	_, err = file.Open("", nil)
	assert.Error(t, err)
}

func TestNoWebhooks(t *testing.T) {
	t.Parallel()
	p, err := file.Open(filepath.Join(t.TempDir(), "u.jsonl"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	_, err = p.HandleWebhook(context.Background(), nil, nil)
	assert.ErrorIs(t, err, billing.ErrUnsupported)
}
