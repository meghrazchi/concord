package transit

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("entropy exhausted") }

func TestEncryptFailsWhenRandomnessFails(t *testing.T) {
	t.Parallel()
	k, err := New(Config{Address: "https://openbao.invalid:8200", KeyName: "k", StaticToken: "t"}, nil)
	require.NoError(t, err)
	k.rand = failingReader{}
	_, err = k.Encrypt(t.Context(), []byte("x"), nil)
	require.ErrorContains(t, err, "randomness")
}
