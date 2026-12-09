// Package memory is the in-memory driver of ports.KeyManager: envelope
// encryption with AES-256-GCM, a fresh 256-bit data key per Encrypt, and a
// key encryption key generated at startup that never leaves the process.
// Ciphertexts cannot be decrypted after a restart, so it is for tests and
// local development only (CONCORD_KEYS_DRIVER=memory, rejected in
// production). It passes porttest.RunKeyManagerSuite like the production
// drivers.
//
// Ciphertext layout (version 1):
//
//	version(1) || nonceKEK(12) || wrappedDEK(32+16) || nonce(12) || sealed(len(plaintext)+16)
//
// The data key is wrapped under the key encryption key with the version byte
// as associated data; the plaintext is sealed under the data key with the
// caller's associated data.
package memory

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"fmt"
	"io"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Name is the driver name used in CONCORD_KEYS_DRIVER.
const Name = "memory"

const (
	version1   = 1
	keySize    = 32
	nonceSize  = 12
	tagSize    = 16
	wrappedLen = keySize + tagSize
	headerLen  = 1 + nonceSize + wrappedLen + nonceSize
)

// KeyManager implements ports.KeyManager in memory.
type KeyManager struct {
	kek  cipher.AEAD
	rand io.Reader
}

var _ ports.KeyManager = (*KeyManager)(nil)

// New returns a key manager with a key encryption key read from random
// (crypto/rand.Reader when nil). random also supplies data keys and nonces.
func New(random io.Reader) (*KeyManager, error) {
	if random == nil {
		random = rand.Reader
	}
	key := make([]byte, keySize)
	if _, err := io.ReadFull(random, key); err != nil {
		return nil, fmt.Errorf("keys memory: generate key encryption key: %w", err)
	}
	kek, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	return &KeyManager{kek: kek, rand: random}, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("keys memory: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("keys memory: %w", err)
	}
	return gcm, nil
}

// Encrypt implements ports.KeyManager.
func (k *KeyManager) Encrypt(ctx context.Context, plaintext, associatedData []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("keys memory: %w", err)
	}
	if len(plaintext) > ports.MaxKeyPlaintextBytes {
		return nil, model.Invalid("plaintext", "must be at most 64 KiB")
	}
	// One read for the data key and both nonces.
	random := make([]byte, keySize+2*nonceSize)
	if _, err := io.ReadFull(k.rand, random); err != nil {
		return nil, fmt.Errorf("keys memory: randomness: %w", err)
	}
	dek, nonceKEK, nonce := random[:keySize], random[keySize:keySize+nonceSize], random[keySize+nonceSize:]
	data, err := newGCM(dek)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, headerLen+len(plaintext)+tagSize)
	out = append(out, version1)
	out = append(out, nonceKEK...)
	out = k.kek.Seal(out, nonceKEK, dek, []byte{version1})
	out = append(out, nonce...)
	return data.Seal(out, nonce, plaintext, associatedData), nil
}

// Decrypt implements ports.KeyManager.
func (k *KeyManager) Decrypt(ctx context.Context, ciphertext, associatedData []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("keys memory: %w", err)
	}
	bad := model.Invalid("ciphertext", "corrupt, sealed by another key, or bound to other associated data")
	if len(ciphertext) < headerLen+tagSize || ciphertext[0] != version1 {
		return nil, bad
	}
	nonceKEK := ciphertext[1 : 1+nonceSize]
	wrapped := ciphertext[1+nonceSize : 1+nonceSize+wrappedLen]
	nonce := ciphertext[1+nonceSize+wrappedLen : headerLen]
	dek, err := k.kek.Open(nil, nonceKEK, wrapped, []byte{version1})
	if err != nil {
		return nil, bad
	}
	data, err := newGCM(dek)
	if err != nil {
		return nil, err
	}
	plaintext, err := data.Open(nil, nonce, ciphertext[headerLen:], associatedData)
	if err != nil {
		return nil, bad
	}
	if plaintext == nil {
		plaintext = []byte{}
	}
	return plaintext, nil
}
