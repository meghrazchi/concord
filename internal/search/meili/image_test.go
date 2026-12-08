package meili_test

import (
	"os"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// meiliImage is the Meilisearch image of the integration tests.
const meiliImage = "getmeili/meilisearch:v1.59.0"

// TestComposeRunsTheTestedImage keeps the local stack on the version the
// integration tests prove (one version, checked where it is copied).
func TestComposeRunsTheTestedImage(t *testing.T) {
	t.Parallel()
	b, err := os.ReadFile("../../../deploy/compose/compose.yaml")
	require.NoError(t, err)
	images := regexp.MustCompile(`(?m)^\s+image:\s*(getmeili/meilisearch\S*)`).FindAllStringSubmatch(string(b), -1)
	require.NotEmpty(t, images, "deploy/compose runs Meilisearch")
	for _, m := range images {
		assert.Equal(t, meiliImage, m[1])
	}
}
