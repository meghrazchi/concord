package envelope_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/blob/envelope"
	keysmemory "github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

const (
	orgA = model.OrgID("org_00000000000000000000000001")
	orgB = model.OrgID("org_00000000000000000000000002")
	key  = "mime/msg_1.eml"
	tag  = 16
)

func keys(t *testing.T) ports.KeyManager {
	t.Helper()
	k, err := keysmemory.New(nil)
	require.NoError(t, err)
	return k
}

func random(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return b
}

func seal(t *testing.T, km ports.KeyManager, plain []byte) []byte {
	t.Helper()
	sealed, n, err := envelope.Seal(t.Context(), km, orgA, key, bytes.NewReader(plain), int64(len(plain))+1)
	require.NoError(t, err)
	require.Equal(t, int64(len(plain)), n)
	return sealed
}

func open(t *testing.T, km ports.KeyManager, org model.OrgID, k string, sealed []byte) ([]byte, error) {
	t.Helper()
	r, err := envelope.Open(t.Context(), km, org, k, bytes.NewReader(sealed))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

// headerLen returns the length of the header of a sealed object.
func headerLen(sealed []byte) int { return 10 + int(binary.BigEndian.Uint16(sealed[8:10])) }

func TestRoundTrip(t *testing.T) {
	t.Parallel()
	keyManager := keys(t)
	for _, size := range []int{0, 1, envelope.ChunkSize - 1, envelope.ChunkSize, envelope.ChunkSize + 1, 3*envelope.ChunkSize + 17} {
		plain := random(t, size)
		sealed := seal(t, keyManager, plain)
		chunks := max(1, (size+envelope.ChunkSize-1)/envelope.ChunkSize)
		assert.Len(t, sealed, headerLen(sealed)+size+chunks*tag, "size %d", size)
		if size > 64 {
			assert.NotContains(t, string(sealed), string(plain[:64]), "the content is not stored in the clear")
		}
		got, err := open(t, keyManager, orgA, key, sealed)
		require.NoError(t, err, "size %d", size)
		assert.Equal(t, plain, got, "size %d", size)

		r, err := envelope.Open(t.Context(), keyManager, orgA, key, iotest.OneByteReader(bytes.NewReader(sealed)))
		require.NoError(t, err)
		got, err = io.ReadAll(iotest.OneByteReader(r))
		require.NoError(t, err, "size %d, one byte at a time", size)
		assert.Equal(t, plain, got)
	}
}

func TestSealingTwiceDiffers(t *testing.T) {
	t.Parallel()
	km := keys(t)
	plain := []byte("same content")
	first, second := seal(t, km, plain), seal(t, km, plain)
	assert.NotEqual(t, first, second, "a fresh data key per blob")
}

func TestSizeLimit(t *testing.T) {
	t.Parallel()
	keyManager := keys(t)
	plain := random(t, 2*envelope.ChunkSize)
	_, n, err := envelope.Seal(t.Context(), keyManager, orgA, key, bytes.NewReader(plain), int64(len(plain)))
	require.NoError(t, err, "exactly at the limit")
	assert.Equal(t, int64(len(plain)), n)
	for _, limit := range []int64{int64(len(plain)) - 1, 10, envelope.ChunkSize} {
		_, _, err = envelope.Seal(t.Context(), keyManager, orgA, key, bytes.NewReader(plain), limit)
		var ve *model.ValidationError
		require.ErrorAs(t, err, &ve, "limit %d", limit)
		assert.Equal(t, "content", ve.Field)
	}
	// The input is not read far beyond the limit.
	_, _, err = envelope.Seal(t.Context(), keyManager, orgA, key, endless{}, 1024)
	require.ErrorIs(t, err, model.ErrInvalid)
}

type endless struct{}

func (endless) Read(p []byte) (int, error) { return len(p), nil }

func TestSealErrors(t *testing.T) {
	t.Parallel()
	keyManager := keys(t)
	boom := errors.New("boom")
	for name, r := range map[string]io.Reader{
		"first chunk":      iotest.ErrReader(boom),
		"after one chunk":  io.MultiReader(bytes.NewReader(random(t, envelope.ChunkSize)), iotest.ErrReader(boom)),
		"inside a chunk":   io.MultiReader(bytes.NewReader(random(t, 10)), iotest.ErrReader(boom)),
		"after two chunks": io.MultiReader(bytes.NewReader(random(t, 2*envelope.ChunkSize)), iotest.ErrReader(boom)),
	} {
		_, _, err := envelope.Seal(t.Context(), keyManager, orgA, key, r, 1<<30)
		require.ErrorIs(t, err, boom, name)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err := envelope.Seal(ctx, keyManager, orgA, key, bytes.NewReader(nil), 10)
	require.Error(t, err)

	_, _, err = envelope.Seal(t.Context(), fakeKeys{encErr: model.ErrUnavailable}, orgA, key, bytes.NewReader(nil), 10)
	require.ErrorIs(t, err, model.ErrUnavailable)
	_, _, err = envelope.Seal(t.Context(), fakeKeys{wrapped: []byte{}}, orgA, key, bytes.NewReader(nil), 10)
	require.Error(t, err, "an empty wrapped key is refused")
	_, _, err = envelope.Seal(t.Context(), fakeKeys{wrapped: make([]byte, 5000)}, orgA, key, bytes.NewReader(nil), 10)
	require.Error(t, err, "an oversized wrapped key is refused")
}

// fakeKeys is a KeyManager with fixed answers.
type fakeKeys struct {
	wrapped []byte
	encErr  error
	dek     []byte
	decErr  error
}

func (f fakeKeys) Encrypt(context.Context, []byte, []byte) ([]byte, error) {
	return f.wrapped, f.encErr
}

func (f fakeKeys) Decrypt(context.Context, []byte, []byte) ([]byte, error) { return f.dek, f.decErr }

// The data key is bound to the organization and the blob key: a blob moved
// to another organization or key does not open.
func TestBoundToOrganizationAndKey(t *testing.T) {
	t.Parallel()
	km := keys(t)
	sealed := seal(t, km, []byte("hello"))
	for name, tc := range map[string]struct {
		org model.OrgID
		key string
	}{
		"other organization": {orgB, key},
		"other key":          {orgA, "mime/msg_2.eml"},
		"shifted separator":  {orgA + "m", "ime/msg_1.eml"},
	} {
		_, err := open(t, km, tc.org, tc.key, sealed)
		require.ErrorIs(t, err, envelope.ErrCorrupt, name)
	}
	_, err := open(t, keys(t), orgA, key, sealed)
	require.ErrorIs(t, err, envelope.ErrCorrupt, "another key encryption key")
}

func TestTamperingIsDetected(t *testing.T) {
	t.Parallel()
	keyManager := keys(t)
	plain := random(t, 2*envelope.ChunkSize+100)
	sealed := seal(t, keyManager, plain)
	headerLength := headerLen(sealed)
	sealedChunkLength := envelope.ChunkSize + tag
	chunk := func(i int) []byte {
		return sealed[headerLength+i*sealedChunkLength : min(len(sealed), headerLength+(i+1)*sealedChunkLength)]
	}
	cat := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	flip := func(at int) []byte {
		b := bytes.Clone(sealed)
		b[at] ^= 1
		return b
	}
	for name, tampered := range map[string][]byte{
		"magic":                    flip(0),
		"chunk size too small":     cat([]byte("CBE1\x00\x00\x00\x01"), sealed[8:]),
		"chunk size changed":       flip(5),
		"wrapped length zero":      cat(sealed[:8], []byte{0, 0}, sealed[10:]),
		"wrapped key":              flip(12),
		"first chunk":              flip(headerLength + 3),
		"last chunk":               flip(len(sealed) - 1),
		"truncated at a boundary":  sealed[:headerLength+2*sealedChunkLength],
		"truncated inside a chunk": sealed[:len(sealed)-5],
		"chunk shorter than a tag": sealed[:headerLength+2*sealedChunkLength+tag-1],
		"chunks swapped":           cat(sealed[:headerLength], chunk(1), chunk(0), chunk(2)),
		"chunk duplicated":         cat(sealed[:headerLength], chunk(0), chunk(0), chunk(1), chunk(2)),
		"data appended":            cat(sealed, []byte("x")),
		"chunk appended":           cat(sealed, chunk(0)),
		"header only":              sealed[:headerLength],
		"truncated header":         sealed[:headerLength-1],
		"truncated prefix":         sealed[:5],
		"empty":                    nil,
	} {
		_, err := open(t, keyManager, orgA, key, tampered)
		require.ErrorIs(t, err, envelope.ErrCorrupt, name)
	}
}

func TestCorruptReaderStaysFailed(t *testing.T) {
	t.Parallel()
	km := keys(t)
	sealed := seal(t, km, random(t, 100))
	sealed[len(sealed)-1] ^= 1
	r, err := envelope.Open(t.Context(), km, orgA, key, bytes.NewReader(sealed))
	require.NoError(t, err)
	buf := make([]byte, 10)
	_, err = r.Read(buf)
	require.ErrorIs(t, err, envelope.ErrCorrupt)
	_, err = r.Read(buf)
	require.ErrorIs(t, err, envelope.ErrCorrupt, "the failure is sticky")
}

func TestOpenErrors(t *testing.T) {
	t.Parallel()
	keyManager := keys(t)
	sealed := seal(t, keyManager, random(t, envelope.ChunkSize+5))
	headerLength := headerLen(sealed)
	boom := errors.New("network")

	for name, src := range map[string]io.Reader{
		"prefix":  iotest.ErrReader(boom),
		"wrapped": io.MultiReader(bytes.NewReader(sealed[:12]), iotest.ErrReader(boom)),
	} {
		_, err := envelope.Open(t.Context(), keyManager, orgA, key, src)
		require.ErrorIs(t, err, boom, name)
		require.NotErrorIs(t, err, envelope.ErrCorrupt, name)
	}
	for name, at := range map[string]int{"in a chunk": headerLength + 10, "at a boundary": headerLength + envelope.ChunkSize + tag} {
		r, err := envelope.Open(t.Context(), keyManager, orgA, key, io.MultiReader(bytes.NewReader(sealed[:at]), iotest.ErrReader(boom)))
		require.NoError(t, err)
		_, err = io.ReadAll(r)
		require.ErrorIs(t, err, boom, name)
		require.NotErrorIs(t, err, envelope.ErrCorrupt, name)
	}

	_, err := envelope.Open(t.Context(), fakeKeys{decErr: model.ErrUnavailable}, orgA, key, bytes.NewReader(sealed))
	require.ErrorIs(t, err, model.ErrUnavailable, "a key manager outage is not corruption")
	require.NotErrorIs(t, err, envelope.ErrCorrupt)
	_, err = envelope.Open(t.Context(), fakeKeys{dek: make([]byte, 16)}, orgA, key, bytes.NewReader(sealed))
	require.ErrorIs(t, err, envelope.ErrCorrupt, "a data key of the wrong size")
	_, err = envelope.Open(t.Context(), fakeKeys{dek: make([]byte, 7)}, orgA, key, bytes.NewReader(sealed))
	require.ErrorIs(t, err, envelope.ErrCorrupt)
}

func TestAssociatedData(t *testing.T) {
	t.Parallel()
	assert.Equal(t, []byte("concord/blob/v1\x00"+string(orgA)+"\x00"+key), envelope.AssociatedData(orgA, key))
	assert.NotEqual(t, envelope.AssociatedData(orgA, key), envelope.AssociatedData(orgB, key))
}
