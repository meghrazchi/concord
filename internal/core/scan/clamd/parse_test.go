package clamd

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func FuzzParseReply(f *testing.F) {
	for _, s := range []string{"stream: OK", "stream: Eicar FOUND", "x ERROR", "", "stream: \xff FOUND"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		res, err := parseReply(s)
		if err != nil {
			assert.False(t, res.Clean, "an error is never clean")
			return
		}
		if res.Clean {
			assert.Equal(t, "stream: OK", s, "only an explicit OK is clean")
			return
		}
		assert.NotEmpty(t, res.Signature)
		assert.LessOrEqual(t, len(res.Signature), maxSignatureLen)
	})
}
