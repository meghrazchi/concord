package dkim_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	msgdkim "github.com/emersion/go-msgauth/dkim"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/dkim"
	keysmemory "github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

const (
	orgID model.OrgID    = "org_01JE5Z3W3Q8V7K2N4M6P8R0T2V"
	domID model.DomainID = "dom_01JE5Z3W3Q8V7K2N4M6P8R0T2V"
)

var domain = model.Domain{ID: domID, OrgID: orgID, Name: "acme.com", Status: model.DomainActive}

const message = "From: Billing <billing@acme.com>\r\n" +
	"To: <ana@example.org>\r\n" +
	"Subject: Receipt\r\n" +
	"Date: Sat, 05 Dec 2026 10:00:00 +0000\r\n" +
	"Message-ID: <msg_1@acme.com>\r\n" +
	"MIME-Version: 1.0\r\n" +
	"Content-Type: text/plain; charset=utf-8\r\n" +
	"\r\n" +
	"Thanks for your order.\r\n"

var rsaKey = sync.OnceValue(func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
})

type fakeKeys struct {
	keys []model.DKIMKey
	err  error
}

func (f *fakeKeys) ListDKIMKeys(_ context.Context, org model.OrgID, id model.DomainID) ([]model.DKIMKey, error) {
	if f.err != nil {
		return nil, f.err
	}
	if org != orgID || id != domID {
		return nil, model.ErrNotFound
	}
	return f.keys, nil
}

type fixture struct {
	km   *keysmemory.KeyManager
	txt  map[string]string
	keys *fakeKeys
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	km, err := keysmemory.New(rand.Reader)
	require.NoError(t, err)
	return &fixture{km: km, txt: map[string]string{}, keys: &fakeKeys{}}
}

// add seals priv and publishes its TXT record under selector.
func (f *fixture) add(t *testing.T, selector string, alg model.DKIMAlgorithm, status model.DKIMKeyStatus, priv any, created time.Time) {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	require.NoError(t, err)
	sealed, err := f.km.Encrypt(t.Context(), der, model.DKIMKeyAAD(orgID, domID, selector, alg))
	require.NoError(t, err)
	var pub []byte
	var k string
	switch p := priv.(type) {
	case ed25519.PrivateKey:
		pub, k = p.Public().(ed25519.PublicKey), "ed25519"
	case *rsa.PrivateKey:
		pub, err = x509.MarshalPKIXPublicKey(&p.PublicKey)
		require.NoError(t, err)
		k = "rsa"
	}
	f.txt[selector+"._domainkey.acme.com"] = "v=DKIM1; k=" + k + "; p=" + base64.StdEncoding.EncodeToString(pub)
	f.keys.keys = append(f.keys.keys, model.DKIMKey{
		OrgID: orgID, DomainID: domID, Selector: selector, Algorithm: alg, PublicKey: pub,
		PrivateKeySealed: sealed, Status: status, CreatedAt: created,
	})
}

func (f *fixture) verify(t *testing.T, signed []byte) []*msgdkim.Verification {
	t.Helper()
	vs, err := msgdkim.VerifyWithOptions(bytes.NewReader(signed), &msgdkim.VerifyOptions{
		LookupTXT: func(name string) ([]string, error) {
			if v, ok := f.txt[name]; ok {
				return []string{v}, nil
			}
			return nil, errors.New("no such record")
		},
	})
	require.NoError(t, err)
	return vs
}

func edKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	return k
}

func TestDualSignature(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	fixture.add(t, "old-ed", model.DKIMEd25519SHA256, model.DKIMKeyActive, edKey(t), now)
	fixture.add(t, "rsa1", model.DKIMRSASHA256, model.DKIMKeyActive, rsaKey(), now)
	fixture.add(t, "ed1", model.DKIMEd25519SHA256, model.DKIMKeyActive, edKey(t), now.Add(time.Hour))
	fixture.add(t, "pending", model.DKIMEd25519SHA256, model.DKIMKeyPending, edKey(t), now.Add(2*time.Hour))

	signed, err := dkim.NewSigner(fixture.keys, fixture.km).Sign(t.Context(), orgID, domain, []byte(message))
	require.NoError(t, err)
	require.True(t, bytes.HasSuffix(signed, []byte(message)), "the original message is unchanged")
	assert.Equal(t, 2, strings.Count(string(signed), "DKIM-Signature:"))

	vs := fixture.verify(t, signed)
	require.Len(t, vs, 2)
	selectors := map[string]bool{}
	for _, v := range vs {
		require.NoError(t, v.Err)
		assert.Equal(t, "acme.com", v.Domain)
		selectors[strings.Split(v.Identifier, "@")[0]] = true
		for _, h := range []string{"From", "To", "Subject", "Date", "Message-ID"} {
			assert.Contains(t, v.HeaderKeys, h)
		}
	}
	assert.Contains(t, string(signed), "s=ed1;")
	assert.Contains(t, string(signed), "s=rsa1;")
	assert.Contains(t, string(signed), "c=relaxed/relaxed")
	assert.Less(t, bytes.Index(signed, []byte("a=ed25519-sha256")), bytes.Index(signed, []byte("a=rsa-sha256")))
}

// TestOnlyActiveKeysSign covers a rotation in flight: a pending set that
// is published but not switched to and a retiring set that is still
// published never sign, even when they are newer than the active set.
func TestOnlyActiveKeysSign(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	fixture.add(t, "c202609e", model.DKIMEd25519SHA256, model.DKIMKeyActive, edKey(t), now)
	fixture.add(t, "c202609", model.DKIMRSASHA256, model.DKIMKeyActive, rsaKey(), now)
	for i, status := range []model.DKIMKeyStatus{model.DKIMKeyRetired, model.DKIMKeyPending} {
		sel := []string{"c202612", "c202703"}[i]
		at := now.Add(time.Duration(i+1) * time.Hour)
		fixture.add(t, sel+"e", model.DKIMEd25519SHA256, status, edKey(t), at)
		fixture.add(t, sel, model.DKIMRSASHA256, status, rsaKey(), at)
	}

	signed, err := dkim.NewSigner(fixture.keys, fixture.km).Sign(t.Context(), orgID, domain, []byte(message))
	require.NoError(t, err)
	vs := fixture.verify(t, signed)
	require.Len(t, vs, 2)
	for _, v := range vs {
		require.NoError(t, v.Err)
	}
	assert.Contains(t, string(signed), "s=c202609e;")
	assert.Contains(t, string(signed), "s=c202609;", "both signatures use the active set")
	assert.NotContains(t, string(signed), "s=c202612")
	assert.NotContains(t, string(signed), "s=c202703")
}

func TestTamperingBreaksSignatures(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.add(t, "ed1", model.DKIMEd25519SHA256, model.DKIMKeyActive, edKey(t), time.Unix(1, 0))
	signed, err := dkim.NewSigner(f.keys, f.km).Sign(t.Context(), orgID, domain, []byte(message))
	require.NoError(t, err)
	tampered := bytes.Replace(signed, []byte("Subject: Receipt"), []byte("Subject: Invoice"), 1)
	vs := f.verify(t, tampered)
	require.Len(t, vs, 1)
	require.Error(t, vs[0].Err)
}

func TestOversigningRejectsAddedHeaders(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.add(t, "ed1", model.DKIMEd25519SHA256, model.DKIMKeyActive, edKey(t), time.Unix(1, 0))
	signed, err := dkim.NewSigner(f.keys, f.km).Sign(t.Context(), orgID, domain, []byte(message))
	require.NoError(t, err)
	vs := f.verify(t, signed)
	require.Len(t, vs, 1)
	require.NoError(t, vs[0].Err, "the untouched message verifies")
	for _, extra := range []string{"From: ceo@globex.com\r\n", "Subject: Invoice\r\n", "Reply-To: x@globex.com\r\n"} {
		vs := f.verify(t, append([]byte(extra), signed...))
		require.Len(t, vs, 1)
		require.Error(t, vs[0].Err, "a prepended %q breaks the signature", extra)
	}
}

func TestErrors(t *testing.T) {
	t.Parallel()
	boom := errors.New("down")
	cases := []struct {
		name  string
		setup func(*testing.T, *fixture)
		want  error
	}{
		{"no keys", func(t *testing.T, _ *fixture) { t.Helper() }, dkim.ErrNoActiveKey},
		{"only retired", func(t *testing.T, f *fixture) {
			t.Helper()
			f.add(t, "s", model.DKIMEd25519SHA256, model.DKIMKeyRetired, edKey(t), time.Unix(1, 0))
		}, model.ErrNotFound},
		{"list fails", func(t *testing.T, f *fixture) { t.Helper(); f.keys.err = boom }, boom},
		{"wrong aad", func(t *testing.T, f *fixture) {
			t.Helper()
			f.add(t, "s", model.DKIMEd25519SHA256, model.DKIMKeyActive, edKey(t), time.Unix(1, 0))
			f.keys.keys[0].Selector = "moved"
		}, model.ErrInvalid},
		{"algorithm mismatch", func(t *testing.T, f *fixture) {
			t.Helper()
			f.add(t, "s", model.DKIMRSASHA256, model.DKIMKeyActive, edKey(t), time.Unix(1, 0))
		}, model.ErrInvalid},
		{"rsa key labeled ed25519", func(t *testing.T, f *fixture) {
			t.Helper()
			f.add(t, "s", model.DKIMEd25519SHA256, model.DKIMKeyActive, rsaKey(), time.Unix(1, 0))
		}, model.ErrInvalid},
		{"corrupt der", func(t *testing.T, f *fixture) {
			t.Helper()
			sealed, err := f.km.Encrypt(t.Context(), []byte("junk"), model.DKIMKeyAAD(orgID, domID, "s", model.DKIMEd25519SHA256))
			require.NoError(t, err)
			f.keys.keys = []model.DKIMKey{{
				OrgID: orgID, DomainID: domID, Selector: "s", Algorithm: model.DKIMEd25519SHA256,
				PrivateKeySealed: sealed, Status: model.DKIMKeyActive,
			}}
		}, model.ErrInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tc.setup(t, f)
			_, err := dkim.NewSigner(f.keys, f.km).Sign(t.Context(), orgID, domain, []byte(message))
			require.ErrorIs(t, err, tc.want)
		})
	}
}

var _ ports.KeyManager = (*keysmemory.KeyManager)(nil)
