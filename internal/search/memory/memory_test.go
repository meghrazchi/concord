package memory_test

import (
	"testing"

	"github.com/meghrazchi/concord/internal/search"
	"github.com/meghrazchi/concord/internal/search/memory"
	"github.com/meghrazchi/concord/internal/search/searchtest"
)

func TestContract(t *testing.T) {
	t.Parallel()
	searchtest.Run(t, func(*testing.T) search.MailIndex { return memory.New() })
}
