// Package envelope is the client-side encryption of stored message content
// (ADR-011 §5): every blob gets a fresh 256-bit data key (DEK), the content
// is sealed under it with AES-256-GCM in fixed-size chunks, and the DEK is
// wrapped by the ports.KeyManager with associated data that binds it to the
// organization and the blob key. A blob copied to another organization or
// key therefore cannot be opened, and any change to the stored bytes is
// detected.
//
// Object layout (version 1):
//
//	magic "CBE1"(4) || chunkSize uint32(4) || wrappedLen uint16(2) || wrappedDEK || chunk_0 || ... || chunk_n
//
// The 10-byte prefix and the wrapped DEK form the header. Each chunk is
// GCM(DEK, nonce_i, plaintext_i, aad = header) of chunkSize plaintext bytes
// (the last may be shorter, and is empty only for empty content), so a chunk
// is chunkSize+16 bytes. nonce_i is the chunk index (uint64, big-endian)
// followed by three zero bytes and a final-chunk flag (1 on the last chunk,
// else 0): reordering, dropping, duplicating or truncating chunks, and
// appending data after the last one, all fail authentication. The DEK is
// never reused, so a counter nonce is safe.
//
// Seal buffers the sealed object (the S3 PUT needs its length, and nothing
// may be stored when the reader fails or the content is too large), which
// is bounded by maxBytes plus 16 bytes per 64 KiB. Open streams: it holds
// one chunk at a time, so reading a 25 MiB message costs 64 KiB of memory.
package envelope

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// ChunkSize is the plaintext bytes per sealed chunk.
const ChunkSize = 64 << 10

const (
	magic     = "CBE1"
	prefixLen = 4 + 4 + 2
	keySize   = 32
	tagSize   = 16
	nonceSize = 12
	// maxWrapped bounds the wrapped DEK read from an object (the local key
	// manager produces about 130 bytes).
	maxWrapped = 4096
	// minChunk and maxChunk bound the chunk size read from an object.
	minChunk = 4 << 10
	maxChunk = 1 << 20
	// aadPrefix separates blob DEKs from every other KeyManager use.
	aadPrefix = "concord/blob/v1\x00"
)

// ErrCorrupt is returned when stored content fails authentication: it was
// changed, truncated, moved to another organization or key, or sealed by a
// key the KeyManager no longer has. It is not a model error: the caller did
// nothing wrong.
var ErrCorrupt = errors.New("blob envelope: content failed authentication")

// AssociatedData is the KeyManager associated data of a blob's DEK:
// "concord/blob/v1" NUL org_id NUL key. Org IDs and blob keys never contain
// NUL, so distinct pairs never collide.
func AssociatedData(orgID model.OrgID, key string) []byte {
	b := make([]byte, 0, len(aadPrefix)+len(orgID)+1+len(key))
	b = append(b, aadPrefix...)
	b = append(b, orgID...)
	b = append(b, 0)
	return append(b, key...)
}

// Seal reads r to the end (at most maxBytes) and returns the sealed object
// and the plaintext length. Errors: a *model.ValidationError on field
// "content" when r holds more than maxBytes; r's error (wrapped); the
// KeyManager's error (model.ErrUnavailable when it cannot be reached); the
// context's error.
func Seal(ctx context.Context, keyManager ports.KeyManager, orgID model.OrgID, key string, plaintext io.Reader, maxBytes int64) ([]byte, int64, error) {
	dek := make([]byte, keySize)
	if _, err := rand.Read(dek); err != nil {
		return nil, 0, fmt.Errorf("blob envelope: data key: %w", err)
	}
	defer clear(dek)
	wrapped, err := keyManager.Encrypt(ctx, dek, AssociatedData(orgID, key))
	if err != nil {
		return nil, 0, fmt.Errorf("blob envelope: wrap data key: %w", err)
	}
	if len(wrapped) == 0 || len(wrapped) > maxWrapped {
		return nil, 0, fmt.Errorf("blob envelope: wrapped data key of %d bytes", len(wrapped))
	}
	hdr := header(ChunkSize, wrapped)
	aead, err := newGCM(dek)
	if err != nil {
		return nil, 0, err
	}

	var out bytes.Buffer
	out.Grow(len(hdr) + ChunkSize + tagSize)
	out.Write(hdr)
	br := bufio.NewReaderSize(io.LimitReader(plaintext, maxBytes+1), ChunkSize)
	buf := make([]byte, ChunkSize)
	var total int64
	for i := uint64(0); ; i++ {
		if err := ctx.Err(); err != nil {
			return nil, 0, fmt.Errorf("blob envelope: %w", err)
		}
		n, last, err := readChunk(br, buf)
		if err != nil {
			return nil, 0, fmt.Errorf("blob envelope: read content: %w", err)
		}
		total += int64(n)
		if total > maxBytes {
			return nil, 0, model.Invalid("content", fmt.Sprintf("exceeds %d bytes", maxBytes))
		}
		out.Write(aead.Seal(nil, nonce(i, last), buf[:n], hdr))
		if last {
			return out.Bytes(), total, nil
		}
	}
}

// readChunk fills buf from br and reports whether it was the last chunk
// (br has nothing after it).
func readChunk(br *bufio.Reader, buf []byte) (int, bool, error) {
	n, err := io.ReadFull(br, buf)
	switch {
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		return n, true, nil
	case err != nil:
		return 0, false, fmt.Errorf("read: %w", err)
	}
	if _, err := br.Peek(1); err != nil {
		if errors.Is(err, io.EOF) {
			return n, true, nil
		}
		return 0, false, fmt.Errorf("read: %w", err)
	}
	return n, false, nil
}

// Open reads the header of a sealed object from src, unwraps its DEK and
// returns a reader of the plaintext. The reader authenticates each chunk
// before returning any of it and returns ErrCorrupt (wrapped) when one
// fails; src's own read errors are returned as they are. Errors of Open:
// ErrCorrupt for a malformed header or a DEK that does not open for orgID
// and key; model.ErrUnavailable from the KeyManager; src's read error.
func Open(ctx context.Context, keyManager ports.KeyManager, orgID model.OrgID, key string, src io.Reader) (io.Reader, error) {
	var prefix [prefixLen]byte
	if _, err := io.ReadFull(src, prefix[:]); err != nil {
		return nil, readErr(err)
	}
	chunk := int(binary.BigEndian.Uint32(prefix[4:8]))
	wlen := int(binary.BigEndian.Uint16(prefix[8:10]))
	if string(prefix[:4]) != magic || chunk < minChunk || chunk > maxChunk || wlen == 0 || wlen > maxWrapped {
		return nil, fmt.Errorf("%w: malformed header", ErrCorrupt)
	}
	wrapped := make([]byte, wlen)
	if _, err := io.ReadFull(src, wrapped); err != nil {
		return nil, readErr(err)
	}
	dek, err := keyManager.Decrypt(ctx, wrapped, AssociatedData(orgID, key))
	if err != nil {
		if errors.Is(err, model.ErrUnavailable) || ctx.Err() != nil {
			return nil, fmt.Errorf("blob envelope: unwrap data key: %w", err)
		}
		return nil, fmt.Errorf("%w: data key", ErrCorrupt)
	}
	aead, err := newGCM(dek)
	clear(dek)
	if err != nil || len(dek) != keySize {
		return nil, fmt.Errorf("%w: data key size", ErrCorrupt)
	}
	return &reader{
		src:    bufio.NewReaderSize(src, chunk+tagSize),
		aead:   aead,
		hdr:    header(chunk, wrapped),
		sealed: make([]byte, chunk+tagSize),
	}, nil
}

// readErr maps a short read of the header: a truncated object is corrupt,
// anything else is the source's failure.
func readErr(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: truncated header", ErrCorrupt)
	}
	return fmt.Errorf("blob envelope: read: %w", err)
}

// reader decrypts chunk by chunk.
type reader struct {
	src    *bufio.Reader
	aead   cipher.AEAD
	hdr    []byte
	sealed []byte
	plain  []byte // decrypted bytes not yet returned
	index  uint64
	done   bool  // the final chunk was opened
	err    error // sticky failure
}

func (r *reader) Read(p []byte) (int, error) {
	for len(r.plain) == 0 {
		switch {
		case r.err != nil:
			return 0, r.err
		case r.done:
			return 0, io.EOF
		}
		r.err = r.next()
	}
	n := copy(p, r.plain)
	r.plain = r.plain[n:]
	return n, nil
}

// next opens the next chunk into r.plain.
func (r *reader) next() error {
	n, last, err := readChunk(r.src, r.sealed)
	if err != nil {
		return fmt.Errorf("blob envelope: read: %w", err)
	}
	if n < tagSize {
		return fmt.Errorf("%w: truncated chunk", ErrCorrupt)
	}
	plain, err := r.aead.Open(r.sealed[:0], nonce(r.index, last), r.sealed[:n], r.hdr)
	if err != nil {
		return fmt.Errorf("%w: chunk %d", ErrCorrupt, r.index)
	}
	r.plain, r.done = plain, last
	r.index++
	return nil
}

func header(chunk int, wrapped []byte) []byte {
	h := make([]byte, prefixLen, prefixLen+len(wrapped))
	copy(h, magic)
	binary.BigEndian.PutUint32(h[4:8], uint32(chunk))         //nolint:gosec // chunk is ChunkSize or checked against maxChunk
	binary.BigEndian.PutUint16(h[8:10], uint16(len(wrapped))) //nolint:gosec // len(wrapped) <= maxWrapped
	return append(h, wrapped...)
}

func nonce(i uint64, last bool) []byte {
	n := make([]byte, nonceSize)
	binary.BigEndian.PutUint64(n, i)
	if last {
		n[nonceSize-1] = 1
	}
	return n
}

// newGCM returns AES-256-GCM under a 32-byte key (the constructors fail
// only for other key sizes).
func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("blob envelope: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("blob envelope: %w", err)
	}
	return aead, nil
}
