// Package local is the "local" driver of ports.KeyManager: envelope
// encryption with AES-256-GCM under key encryption keys (KEKs) supplied by
// configuration (CONCORD_KEYS_DRIVER=local, CONCORD_KEYS_LOCAL_KEKS). It
// survives restarts, unlike the memory driver, and supports KEK rotation: the
// last key of the keyring encrypts, every key decrypts, and each ciphertext
// names the KEK that wrapped its data key.
//
// Keyring format:
//
//	v1:<base64 of 32 bytes>,v2:<base64 of 32 bytes>
//
// Key ids are 1-16 characters [a-z0-9]; standard or URL-safe base64, with or
// without padding, is accepted.
//
// Ciphertext layout (format version 1):
//
//	format(1) || idLen(1) || id || nonceKEK(12) || wrappedDEK(32+16) || nonce(12) || sealed(len(plaintext)+16)
//
// A fresh 256-bit data key is drawn for every Encrypt. The data key is
// wrapped under the KEK with the header (format || idLen || id) as associated
// data; the plaintext is sealed under the data key with the caller's
// associated data.
package local

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Name is the driver name used in CONCORD_KEYS_DRIVER.
const Name = "local"

const (
	formatV1   = 1
	keySize    = 32
	nonceSize  = 12
	tagSize    = 16
	wrappedLen = keySize + tagSize
	maxIDLen   = 16
	maxKeys    = 64
)

// ErrKeyring is returned for a malformed keyring. Its messages never contain
// key material.
var ErrKeyring = errors.New("keys local: invalid keyring")

// Key is one key encryption key of a keyring.
type Key struct {
	// ID names the key inside ciphertexts.
	ID string
	// Secret is the 32-byte AES-256 key.
	Secret []byte
}

// ParseKeyring parses "id:<base64>,id:<base64>". The order is kept: the last
// key encrypts.
func ParseKeyring(s string) ([]Key, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("%w: no keys", ErrKeyring)
	}
	parts := strings.Split(s, ",")
	if len(parts) > maxKeys {
		return nil, fmt.Errorf("%w: more than %d keys", ErrKeyring, maxKeys)
	}
	keys := make([]Key, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for i, part := range parts {
		id, enc, ok := strings.Cut(strings.TrimSpace(part), ":")
		if !ok {
			return nil, fmt.Errorf("%w: entry %d is not id:base64", ErrKeyring, i+1)
		}
		if !validID(id) {
			return nil, fmt.Errorf("%w: entry %d: id must be 1-%d characters [a-z0-9]", ErrKeyring, i+1, maxIDLen)
		}
		if seen[id] {
			return nil, fmt.Errorf("%w: duplicate key id %q", ErrKeyring, id)
		}
		seen[id] = true
		secret, err := decodeBase64(enc)
		if err != nil || len(secret) != keySize {
			return nil, fmt.Errorf("%w: key %q must be %d bytes of base64", ErrKeyring, id, keySize)
		}
		keys = append(keys, Key{ID: id, Secret: secret})
	}
	return keys, nil
}

func validID(id string) bool {
	if id == "" || len(id) > maxIDLen {
		return false
	}
	for i := range len(id) {
		c := id[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func decodeBase64(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, nil
		}
	}
	return nil, errors.New("not base64")
}

// KeyManager implements ports.KeyManager with configured KEKs. It is safe for
// concurrent use.
type KeyManager struct {
	keks    map[string]cipher.AEAD
	current string
	rand    io.Reader
}

var _ ports.KeyManager = (*KeyManager)(nil)

// New parses keyring (the CONCORD_KEYS_LOCAL_KEKS value) and returns a key
// manager that encrypts with its last key.
func New(keyring string) (*KeyManager, error) {
	keys, err := ParseKeyring(keyring)
	if err != nil {
		return nil, err
	}
	return NewFromKeys(keys, nil)
}

// NewFromKeys returns a key manager over keys (the last one encrypts). r
// supplies data keys and nonces; nil means crypto/rand.Reader.
func NewFromKeys(keys []Key, r io.Reader) (*KeyManager, error) {
	if len(keys) == 0 {
		return nil, fmt.Errorf("%w: no keys", ErrKeyring)
	}
	if r == nil {
		r = rand.Reader
	}
	k := &KeyManager{keks: make(map[string]cipher.AEAD, len(keys)), rand: r}
	for _, key := range keys {
		if !validID(key.ID) || len(key.Secret) != keySize {
			return nil, fmt.Errorf("%w: key %q", ErrKeyring, key.ID)
		}
		if _, dup := k.keks[key.ID]; dup {
			return nil, fmt.Errorf("%w: duplicate key id %q", ErrKeyring, key.ID)
		}
		gcm, err := newGCM(key.Secret)
		if err != nil {
			return nil, err
		}
		k.keks[key.ID] = gcm
	}
	k.current = keys[len(keys)-1].ID
	return k, nil
}

// CurrentKeyID returns the id of the key that encrypts.
func (k *KeyManager) CurrentKeyID() string { return k.current }

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("keys local: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("keys local: %w", err)
	}
	return gcm, nil
}

func header(id string) []byte {
	h := make([]byte, 0, 2+len(id))
	h = append(h, formatV1, byte(len(id))) //nolint:gosec // G115: ids are validated to at most maxIDLen (16) bytes
	return append(h, id...)
}

// Encrypt implements ports.KeyManager.
func (k *KeyManager) Encrypt(ctx context.Context, plaintext, associatedData []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("keys local: %w", err)
	}
	if len(plaintext) > ports.MaxKeyPlaintextBytes {
		return nil, model.Invalid("plaintext", "must be at most 64 KiB")
	}
	random := make([]byte, keySize+2*nonceSize)
	if _, err := io.ReadFull(k.rand, random); err != nil {
		return nil, fmt.Errorf("keys local: randomness: %w", err)
	}
	dek, nonceKEK, nonce := random[:keySize], random[keySize:keySize+nonceSize], random[keySize+nonceSize:]
	data, err := newGCM(dek)
	if err != nil {
		return nil, err
	}
	hdr := header(k.current)
	out := make([]byte, 0, len(hdr)+nonceSize+wrappedLen+nonceSize+len(plaintext)+tagSize)
	out = append(out, hdr...)
	out = append(out, nonceKEK...)
	out = k.keks[k.current].Seal(out, nonceKEK, dek, hdr)
	out = append(out, nonce...)
	return data.Seal(out, nonce, plaintext, associatedData), nil
}

// Decrypt implements ports.KeyManager.
func (k *KeyManager) Decrypt(ctx context.Context, ciphertext, associatedData []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("keys local: %w", err)
	}
	bad := model.Invalid("ciphertext", "corrupt, sealed by another key, or bound to other associated data")
	if len(ciphertext) < 2 || ciphertext[0] != formatV1 {
		return nil, bad
	}
	idLen := int(ciphertext[1])
	hdrLen := 2 + idLen
	if idLen == 0 || idLen > maxIDLen || len(ciphertext) < hdrLen+nonceSize+wrappedLen+nonceSize+tagSize {
		return nil, bad
	}
	kek, ok := k.keks[string(ciphertext[2:hdrLen])]
	if !ok {
		return nil, bad
	}
	rest := ciphertext[hdrLen:]
	nonceKEK, wrapped := rest[:nonceSize], rest[nonceSize:nonceSize+wrappedLen]
	nonce := rest[nonceSize+wrappedLen : nonceSize+wrappedLen+nonceSize]
	dek, err := kek.Open(nil, nonceKEK, wrapped, ciphertext[:hdrLen])
	if err != nil {
		return nil, bad
	}
	data, err := newGCM(dek)
	if err != nil {
		return nil, err
	}
	plaintext, err := data.Open(nil, nonce, rest[nonceSize+wrappedLen+nonceSize:], associatedData)
	if err != nil {
		return nil, bad
	}
	if plaintext == nil {
		plaintext = []byte{}
	}
	return plaintext, nil
}
