package rpc

import (
	"bytes"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/core/model"
)

func TestIdentEnums(t *testing.T) {
	t.Parallel()
	assert.Equal(t, corev1.CredentialKind_CREDENTIAL_KIND_UNSPECIFIED, identKindToProto("root"))
	assert.Equal(t, model.CredentialKind(""), identKindFromProto(corev1.CredentialKind(99)))
	assert.Equal(t, model.SuppressionReason("unknown"), identReasonFromProto(corev1.SuppressionReason(99)))
	assert.Equal(t, corev1.SuppressionReason_SUPPRESSION_REASON_UNSPECIFIED, identReasonToProto("bogus"))
	assert.Equal(t, model.Stream("unknown"), identStreamFromProto(corev1.Stream(99)))
	assert.Equal(t, corev1.Stream_STREAM_UNSPECIFIED, identStreamToProto(model.StreamAll))
	for pr, mr := range suppressionReasons {
		assert.Equal(t, pr, identReasonToProto(mr))
		assert.Equal(t, mr, identReasonFromProto(pr))
	}
	for _, s := range []model.Stream{model.StreamTransactional, model.StreamMarketing, model.StreamAll} {
		assert.Equal(t, s, identStreamFromProto(identStreamToProto(s)))
	}
	assert.Nil(t, identTimestamp(model.Domain{}.CreatedAt))
	d, err := identDuration(nil)
	require.NoError(t, err)
	assert.Zero(t, d)
}

func TestIdentFailLogsInfrastructureErrors(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	err := identFail(t.Context(), log, "/p", errors.New("db exploded"))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "db exploded", "causes never reach the client")
	assert.Contains(t, buf.String(), "db exploded")

	buf.Reset()
	require.Error(t, identFail(t.Context(), log, "/p", model.ErrNotFound))
	assert.Empty(t, buf.String(), "domain errors are not logged")
}
