package credential

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHashDefaultParams(t *testing.T) {
	t.Parallel()
	secret := []byte("0123456789abcdef0123456789abcdef")
	enc, err := hashArgon2id(secret, DefaultParams, nil)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(enc, "$argon2id$v=19$m=19456,t=2,p=1$"), enc)
	ok, err := verifyArgon2id(enc, secret)
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = verifyArgon2id(enc, []byte("0123456789abcdef0123456789abcdeX"))
	require.NoError(t, err)
	assert.False(t, ok)

	other, err := hashArgon2id(secret, DefaultParams, nil)
	require.NoError(t, err)
	assert.NotEqual(t, enc, other, "salts are random")
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("no entropy") }

func TestHashErrors(t *testing.T) {
	t.Parallel()
	_, err := hashArgon2id([]byte("x"), cheap, errReader{})
	require.ErrorContains(t, err, "salt")
	_, err = hashArgon2id([]byte("x"), Params{Memory: 1 << 30, Time: 1, Threads: 1}, nil)
	require.Error(t, err)

	good, err := hashArgon2id([]byte("x"), cheap, nil)
	require.NoError(t, err)
	parts := strings.Split(good, "$")
	salt, sum := parts[4], parts[5]
	bad := []string{
		"",
		"$argon2i$v=19$m=64,t=1,p=1$" + salt + "$" + sum,
		"$argon2id$v=18$m=64,t=1,p=1$" + salt + "$" + sum,
		"$argon2id$v=19$m=64,t=1$p=1$" + salt,
		"$argon2id$v=19$m=64,t=1,p$" + salt + "$" + sum,
		"$argon2id$v=19$m=64,t=x,p=1$" + salt + "$" + sum,
		"$argon2id$v=19$m=64,t=1,p=99$" + salt + "$" + sum,
		"$argon2id$v=19$m=64,t=1,q=1$" + salt + "$" + sum,
		"$argon2id$v=19$m=999999999,t=1,p=1$" + salt + "$" + sum,
		"$argon2id$v=19$m=64,t=99,p=1$" + salt + "$" + sum,
		"$argon2id$v=19$m=64,t=1,p=1$!!$" + sum,
		"$argon2id$v=19$m=64,t=1,p=1$YQ$" + sum,
		"$argon2id$v=19$m=64,t=1,p=1$" + salt + "$!!",
		"$argon2id$v=19$m=64,t=1,p=1$" + salt + "$YQ",
		"x$argon2id$v=19$m=64,t=1,p=1$" + salt + "$" + sum,
	}
	for _, enc := range bad {
		_, err := verifyArgon2id(enc, []byte("x"))
		require.ErrorIs(t, err, errMalformedHash, enc)
	}
}

func FuzzParseHash(f *testing.F) {
	good, err := hashArgon2id([]byte("x"), cheap, nil)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(good)
	f.Add("$argon2id$v=19$m=64,t=1,p=1$AAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAA")
	f.Fuzz(func(t *testing.T, enc string) {
		p, salt, sum, err := parseHash(enc)
		if err != nil {
			require.ErrorIs(t, err, errMalformedHash)
			return
		}
		require.True(t, p.valid())
		require.GreaterOrEqual(t, len(salt), minSaltLen)
		require.LessOrEqual(t, len(sum), maxHashLen)
	})
}

func TestExportedHashing(t *testing.T) {
	t.Parallel()
	p := Params{Memory: 64, Time: 1, Threads: 1}
	h, err := HashSecret([]byte("correct horse"), p)
	require.NoError(t, err)
	ok, err := VerifySecret(h, []byte("correct horse"))
	require.NoError(t, err)
	assert.True(t, ok)
	ok, err = VerifySecret(h, []byte("wrong"))
	require.NoError(t, err)
	assert.False(t, ok)
	_, err = VerifySecret("$bcrypt$", []byte("x"))
	require.Error(t, err)
	_, err = HashSecret([]byte("x"), Params{})
	require.Error(t, err)
}
