package domain

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"fmt"

	"github.com/meghrazchi/concord/internal/core/model"
)

// RSABits is the size of generated RSA DKIM keys.
const RSABits = 2048

// KeyPair is one generated DKIM key pair.
type KeyPair struct {
	// Algorithm is the signing algorithm.
	Algorithm model.DKIMAlgorithm
	// PublicKey is the p= value before base64: PKIX DER for RSA, the raw 32
	// bytes for Ed25519.
	PublicKey []byte
	// PrivateKey is the PKCS #8 DER private key. Callers seal it and clear it.
	PrivateKey []byte
}

// KeyGenerator returns a fresh RSA and Ed25519 key pair for dual signing.
type KeyGenerator func() ([]KeyPair, error)

// GenerateKeys is the default KeyGenerator: RSA-2048 and Ed25519 from
// crypto/rand.
func GenerateKeys() ([]KeyPair, error) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, RSABits)
	if err != nil {
		return nil, fmt.Errorf("domain: generate rsa key: %w", err)
	}
	rsaPub, err := x509.MarshalPKIXPublicKey(&rsaKey.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("domain: marshal rsa public key: %w", err)
	}
	rsaPriv, err := x509.MarshalPKCS8PrivateKey(rsaKey)
	if err != nil {
		return nil, fmt.Errorf("domain: marshal rsa private key: %w", err)
	}
	edPub, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("domain: generate ed25519 key: %w", err)
	}
	edPriv, err := x509.MarshalPKCS8PrivateKey(edKey)
	if err != nil {
		return nil, fmt.Errorf("domain: marshal ed25519 private key: %w", err)
	}
	return []KeyPair{
		{Algorithm: model.DKIMRSASHA256, PublicKey: rsaPub, PrivateKey: rsaPriv},
		{Algorithm: model.DKIMEd25519SHA256, PublicKey: []byte(edPub), PrivateKey: edPriv},
	}, nil
}

// selectorFor returns the DNS selector of a key: the domain's base selector
// for RSA and the base selector plus "e" for Ed25519 (c202612, c202612e).
func selectorFor(base string, alg model.DKIMAlgorithm) string {
	if alg == model.DKIMEd25519SHA256 {
		return base + "e"
	}
	return base
}
