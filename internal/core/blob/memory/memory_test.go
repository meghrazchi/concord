package memory_test

import (
	"testing"

	"github.com/meghrazchi/concord/internal/core/blob/memory"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
)

func TestContract(t *testing.T) {
	t.Parallel()
	porttest.RunBlobStoreSuite(t, func(*testing.T) ports.BlobStore { return memory.New() })
}
