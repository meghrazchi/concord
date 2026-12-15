package template

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMessageIsTheCallerFacingText(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"a failure", fail(ErrSyntax, "line 3: unterminated tag"), "line 3: unterminated tag"},
		{"a wrapped failure", fmt.Errorf("outer: %w", fail(ErrLimit, "too big")), "too big"},
		{"a foreign error", errors.New("template: boom"), "boom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, Message(tc.err))
		})
	}
}

func TestInPartKeepsTheClass(t *testing.T) {
	t.Parallel()
	err := inPart("subject", fail(ErrLimit, "too long"))
	require.ErrorIs(t, err, ErrLimit)
	assert.Equal(t, "subject: too long", Message(err))

	foreign := errors.New("plain")
	assert.Equal(t, foreign, inPart("html", foreign), "an error of no class passes through")
}
