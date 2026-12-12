package acmeissuer

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBundleOfRefusesAnEmptyOrUnparsableChain(t *testing.T) {
	t.Parallel()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	_, err = bundleOf(nil, key)
	require.ErrorContains(t, err, "no certificate")

	_, err = bundleOf([][]byte{[]byte("not a certificate")}, key)
	require.ErrorContains(t, err, "leaf")
}
