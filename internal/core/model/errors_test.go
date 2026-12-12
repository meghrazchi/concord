package model_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestInconsistentErrorIsATemporaryFailureNotAMissingRecord(t *testing.T) {
	t.Parallel()
	err := fmt.Errorf("lookup: %w", &model.InconsistentError{Servers: []string{"ns2.dns.example"}})
	require.ErrorIs(t, err, model.ErrInconsistent)
	require.ErrorIs(t, err, model.ErrUnavailable)
	require.NotErrorIs(t, err, model.ErrNotFound)
	assert.Contains(t, err.Error(), "1 of them differ")
}
