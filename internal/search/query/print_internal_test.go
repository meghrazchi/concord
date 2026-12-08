package query

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The parser never hands these to the printer; the printer still refuses
// them, so a hand-built tree cannot print as different syntax.
func TestBareWordRejectsSyntax(t *testing.T) {
	t.Parallel()
	for _, w := range []string{"", "-x", "AND", "OR", "NOT", "a b", "a(b", "a)b", `a"b`, "from:x"} {
		assert.False(t, bareWord(w), w)
	}
	assert.True(t, bareWord("invoice"))
}

func TestRenderLeafUnknownNodeIsEmpty(t *testing.T) {
	t.Parallel()
	assert.Empty(t, renderLeaf(nil))
}
