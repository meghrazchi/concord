package mailimport

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPreservedFlags(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		have []string
		want []string
	}{
		{"all four in a fixed order", []string{`\Draft`, `\Answered`, `\Flagged`, `\Seen`}, []string{`\Seen`, `\Flagged`, `\Answered`, `\Draft`}},
		{"canonical spelling", []string{`\seen`, `\FLAGGED`}, []string{`\Seen`, `\Flagged`}},
		{"deleted and recent are dropped", []string{`\Deleted`, `\Recent`, `\Seen`}, []string{`\Seen`}},
		{"keywords are dropped", []string{"$Forwarded", "Work"}, nil},
		{"duplicates collapse", []string{`\Seen`, `\Seen`}, []string{`\Seen`}},
		{"none", nil, nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, test.want, PreservedFlags(test.have))
		})
	}
}
