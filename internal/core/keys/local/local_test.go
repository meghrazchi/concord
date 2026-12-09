package local_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/keys/local"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/ports/porttest"
)

func randomKey(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(b)
}

func TestContract(t *testing.T) {
	t.Parallel()
	porttest.RunKeyManagerSuite(t, func(t *testing.T) ports.KeyManager {
		t.Helper()
		k, err := local.New("v1:" + randomKey(t) + ",v2:" + randomKey(t))
		require.NoError(t, err)
		return k
	})
}

func TestParseKeyring(t *testing.T) {
	t.Parallel()
	k32 := randomKey(t)
	raw := strings.TrimRight(base64.RawURLEncoding.EncodeToString(make([]byte, 32)), "=")
	tests := []struct {
		name    string
		in      string
		wantIDs []string
		wantErr bool
	}{
		{name: "one key", in: "v1:" + k32, wantIDs: []string{"v1"}},
		{name: "two keys with spaces", in: " v1:" + k32 + " , v2:" + k32 + " ", wantIDs: []string{"v1", "v2"}},
		{name: "raw url base64", in: "k:" + raw, wantIDs: []string{"k"}},
		{name: "empty", in: "  ", wantErr: true},
		{name: "missing colon", in: "v1" + k32, wantErr: true},
		{name: "bad id", in: "V1:" + k32, wantErr: true},
		{name: "empty id", in: ":" + k32, wantErr: true},
		{name: "long id", in: strings.Repeat("a", 17) + ":" + k32, wantErr: true},
		{name: "duplicate", in: "v1:" + k32 + ",v1:" + k32, wantErr: true},
		{name: "short key", in: "v1:" + base64.StdEncoding.EncodeToString(make([]byte, 16)), wantErr: true},
		{name: "not base64", in: "v1:***", wantErr: true},
		{name: "too many", in: strings.Repeat("a:"+k32+",", 64) + "a:" + k32, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			keys, err := local.ParseKeyring(tt.in)
			if tt.wantErr {
				require.ErrorIs(t, err, local.ErrKeyring)
				assert.NotContains(t, err.Error(), k32, "key material never appears in errors")
				return
			}
			require.NoError(t, err)
			ids := make([]string, 0, len(keys))
			for _, k := range keys {
				ids = append(ids, k.ID)
				assert.Len(t, k.Secret, 32)
			}
			assert.Equal(t, tt.wantIDs, ids)
		})
	}
}

func TestRotation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	firstKey, secondKey := randomKey(t), randomKey(t)
	old, err := local.New("v1:" + firstKey)
	require.NoError(t, err)
	assert.Equal(t, "v1", old.CurrentKeyID())
	ctOld, err := old.Encrypt(ctx, []byte("secret"), []byte("aad"))
	require.NoError(t, err)

	rotated, err := local.New("v1:" + firstKey + ",v2:" + secondKey)
	require.NoError(t, err)
	assert.Equal(t, "v2", rotated.CurrentKeyID())
	got, err := rotated.Decrypt(ctx, ctOld, []byte("aad"))
	require.NoError(t, err, "old ciphertexts stay readable after rotation")
	assert.Equal(t, []byte("secret"), got)

	ctNew, err := rotated.Encrypt(ctx, []byte("secret"), []byte("aad"))
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(ctNew, []byte{1, 2, 'v', '2'}), "new ciphertexts name the new key")
	_, err = old.Decrypt(ctx, ctNew, []byte("aad"))
	require.ErrorIs(t, err, model.ErrInvalid, "a manager without v2 cannot decrypt")

	retired, err := local.New("v2:" + secondKey)
	require.NoError(t, err)
	_, err = retired.Decrypt(ctx, ctOld, []byte("aad"))
	require.ErrorIs(t, err, model.ErrInvalid, "dropping v1 makes its ciphertexts unreadable")
}

func TestNewFromKeysValidation(t *testing.T) {
	t.Parallel()
	good := make([]byte, 32)
	tests := []struct {
		name string
		keys []local.Key
	}{
		{"none", nil},
		{"bad id", []local.Key{{ID: "A", Secret: good}}},
		{"short secret", []local.Key{{ID: "a", Secret: good[:31]}}},
		{"duplicate", []local.Key{{ID: "a", Secret: good}, {ID: "a", Secret: good}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := local.NewFromKeys(tt.keys, nil)
			require.ErrorIs(t, err, local.ErrKeyring)
		})
	}
	_, err := local.New("")
	require.ErrorIs(t, err, local.ErrKeyring)
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("no entropy") }

func TestFailures(t *testing.T) {
	t.Parallel()
	k, err := local.NewFromKeys([]local.Key{{ID: "a", Secret: make([]byte, 32)}}, failingReader{})
	require.NoError(t, err)
	_, err = k.Encrypt(t.Context(), []byte("x"), nil)
	require.ErrorContains(t, err, "randomness")

	k, err = local.New("v1:" + randomKey(t))
	require.NoError(t, err)
	ciphertext, err := k.Encrypt(t.Context(), []byte("x"), nil)
	require.NoError(t, err)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = k.Encrypt(canceled, []byte("x"), nil)
	require.ErrorIs(t, err, context.Canceled)
	_, err = k.Decrypt(canceled, ciphertext, nil)
	require.ErrorIs(t, err, context.Canceled)

	for _, bad := range [][]byte{
		{2, 2, 'v', '1'},
		append([]byte{1, 0}, ciphertext[2:]...),
		append([]byte{1, 17}, ciphertext[2:]...),
	} {
		_, err = k.Decrypt(t.Context(), bad, nil)
		require.ErrorIs(t, err, model.ErrInvalid)
	}
}

func FuzzDecrypt(f *testing.F) {
	k, err := local.New("v1:" + base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		f.Fatal(err)
	}
	ct, err := k.Encrypt(context.Background(), []byte("seed"), nil)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(ct)
	f.Add([]byte{1, 2, 'v', '1'})
	f.Fuzz(func(t *testing.T, in []byte) {
		got, err := k.Decrypt(t.Context(), in, nil)
		if err != nil {
			require.ErrorIs(t, err, model.ErrInvalid)
			return
		}
		require.NotNil(t, got)
	})
}

func FuzzParseKeyring(f *testing.F) {
	f.Add("v1:" + base64.StdEncoding.EncodeToString(make([]byte, 32)))
	f.Add("a:b,c:d")
	f.Fuzz(func(t *testing.T, in string) {
		keys, err := local.ParseKeyring(in)
		if err != nil {
			require.ErrorIs(t, err, local.ErrKeyring)
			return
		}
		require.NotEmpty(t, keys)
		for _, k := range keys {
			require.Len(t, k.Secret, 32)
		}
	})
}
