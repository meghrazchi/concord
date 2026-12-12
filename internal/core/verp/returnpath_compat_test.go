package verp_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/verp"
	"github.com/meghrazchi/concord/test/e2e/returnpath"
)

// TestE2EReturnPathMatchesCodec pins the end-to-end suite's restatement of
// the token layout (test/e2e/returnpath) to this codec: if the layout or the
// MAC changes, the suite's hard-bounce proof would be refused as an invalid
// return path, so this fails first.
func TestE2EReturnPathMatchesCodec(t *testing.T) {
	t.Parallel()
	secret := []byte("concord-dev-verp-secret-not-for-prod-0001")
	codec, err := verp.New(secret)
	require.NoError(t, err)
	organizationUUID := model.UUID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	messageUUID := model.UUID{16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1}

	for _, position := range []int{0, 1, 255} {
		want, err := codec.LocalPart(verp.Token{
			OrgID: model.NewOrgID(organizationUUID), MessageID: model.NewMessageID(messageUUID), Recipient: position,
		})
		require.NoError(t, err)
		got := returnpath.LocalPart(secret, organizationUUID, messageUUID, byte(position))
		assert.Equal(t, want, got, "recipient position %d", position)
	}
}
