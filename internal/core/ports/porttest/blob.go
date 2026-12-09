package porttest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// BlobStoreFactory returns a fresh, empty BlobStore.
type BlobStoreFactory func(t *testing.T) ports.BlobStore

// RunBlobStoreSuite checks ports.BlobStore.
func RunBlobStoreSuite(t *testing.T, newBlobs BlobStoreFactory) {
	t.Helper()
	const limit = 1 << 20
	orgA := model.NewOrgID(newUUID(t))
	orgB := model.NewOrgID(newUUID(t))
	content := []byte("From: a@acme.example\r\nTo: b@example.org\r\n\r\nhello\r\n")

	read := func(t *testing.T, b ports.BlobStore, org model.OrgID, key string) []byte {
		t.Helper()
		rc, err := b.Get(t.Context(), org, key)
		require.NoError(t, err)
		defer func() { require.NoError(t, rc.Close()) }()
		got, err := io.ReadAll(rc)
		require.NoError(t, err)
		return got
	}

	t.Run("put and get", func(t *testing.T) {
		b := newBlobs(t)
		n, err := b.Put(t.Context(), orgA, "mime/msg_1.eml", bytes.NewReader(content), limit)
		require.NoError(t, err)
		assert.Equal(t, int64(len(content)), n)
		assert.Equal(t, content, read(t, b, orgA, "mime/msg_1.eml"))
		n, err = b.Put(t.Context(), orgA, "empty", bytes.NewReader(nil), limit)
		require.NoError(t, err)
		assert.Zero(t, n)
		assert.Empty(t, read(t, b, orgA, "empty"))
	})

	t.Run("content exactly at the limit", func(t *testing.T) {
		b := newBlobs(t)
		n, err := b.Put(t.Context(), orgA, "k", bytes.NewReader(content), int64(len(content)))
		require.NoError(t, err)
		assert.Equal(t, int64(len(content)), n)
	})

	t.Run("content over the limit stores nothing", func(t *testing.T) {
		b := newBlobs(t)
		_, err := b.Put(t.Context(), orgA, "k", bytes.NewReader(content), int64(len(content)-1))
		require.ErrorIs(t, err, model.ErrInvalid)
		var ve *model.ValidationError
		require.ErrorAs(t, err, &ve)
		assert.Equal(t, "content", ve.Field)
		_, err = b.Get(t.Context(), orgA, "k")
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = b.Put(t.Context(), orgA, "k", bytes.NewReader(content), limit)
		require.NoError(t, err, "the key is still free")
	})

	t.Run("blobs are immutable", func(t *testing.T) {
		b := newBlobs(t)
		_, err := b.Put(t.Context(), orgA, "k", bytes.NewReader(content), limit)
		require.NoError(t, err)
		_, err = b.Put(t.Context(), orgA, "k", strings.NewReader("other"), limit)
		require.ErrorIs(t, err, model.ErrConflict)
		assert.Equal(t, content, read(t, b, orgA, "k"))
	})

	t.Run("tenant isolation", func(t *testing.T) {
		b := newBlobs(t)
		_, err := b.Put(t.Context(), orgA, "k", bytes.NewReader(content), limit)
		require.NoError(t, err)
		_, err = b.Get(t.Context(), orgB, "k")
		require.ErrorIs(t, err, model.ErrNotFound)
		require.ErrorIs(t, b.Delete(t.Context(), orgB, "k"), model.ErrNotFound)
		_, err = b.Put(t.Context(), orgB, "k", strings.NewReader("b"), limit)
		require.NoError(t, err, "the same key in another organization is another blob")
		assert.Equal(t, content, read(t, b, orgA, "k"))
		assert.Equal(t, []byte("b"), read(t, b, orgB, "k"))
	})

	t.Run("delete", func(t *testing.T) {
		b := newBlobs(t)
		_, err := b.Put(t.Context(), orgA, "k", bytes.NewReader(content), limit)
		require.NoError(t, err)
		require.NoError(t, b.Delete(t.Context(), orgA, "k"))
		_, err = b.Get(t.Context(), orgA, "k")
		require.ErrorIs(t, err, model.ErrNotFound)
		require.ErrorIs(t, b.Delete(t.Context(), orgA, "k"), model.ErrNotFound)
	})

	t.Run("stored content is a copy", func(t *testing.T) {
		b := newBlobs(t)
		buf := bytes.Clone(content)
		_, err := b.Put(t.Context(), orgA, "k", bytes.NewReader(buf), limit)
		require.NoError(t, err)
		buf[0] = 'X'
		got := read(t, b, orgA, "k")
		assert.Equal(t, content, got)
		got[0] = 'Y'
		assert.Equal(t, content, read(t, b, orgA, "k"))
	})

	t.Run("invalid arguments", func(t *testing.T) {
		blobs := newBlobs(t)
		badKeys := []string{"", "/abs", "a b", "../x", "a/../b", "k\x00", strings.Repeat("k", ports.MaxBlobKeyLength+1)}
		for _, key := range badKeys {
			_, err := blobs.Put(t.Context(), orgA, key, bytes.NewReader(content), limit)
			require.ErrorIs(t, err, model.ErrInvalid, "put %q", key)
			_, err = blobs.Get(t.Context(), orgA, key)
			require.ErrorIs(t, err, model.ErrInvalid, "get %q", key)
			require.ErrorIs(t, blobs.Delete(t.Context(), orgA, key), model.ErrInvalid, "delete %q", key)
		}
		_, err := blobs.Put(t.Context(), orgA, strings.Repeat("k", ports.MaxBlobKeyLength), bytes.NewReader(content), limit)
		require.NoError(t, err, "a key of the maximum length")
		_, err = blobs.Put(t.Context(), "", "k", bytes.NewReader(content), limit)
		require.ErrorIs(t, err, model.ErrInvalid, "empty organization")
		_, err = blobs.Put(t.Context(), orgA, "k", bytes.NewReader(content), 0)
		require.ErrorIs(t, err, model.ErrInvalid, "maxBytes 0")
	})

	t.Run("reader failure stores nothing", func(t *testing.T) {
		b := newBlobs(t)
		boom := errors.New("boom")
		_, err := b.Put(t.Context(), orgA, "k", io.MultiReader(bytes.NewReader(content), errReader{boom}), limit)
		require.ErrorIs(t, err, boom)
		_, err = b.Get(t.Context(), orgA, "k")
		require.ErrorIs(t, err, model.ErrNotFound)
	})

	t.Run("canceled context", func(t *testing.T) {
		b := newBlobs(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := b.Put(ctx, orgA, "k", bytes.NewReader(content), limit)
		require.Error(t, err)
		_, err = b.Get(t.Context(), orgA, "k")
		require.ErrorIs(t, err, model.ErrNotFound)
	})
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }
