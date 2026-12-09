// Package dkim signs outbound messages with the sending domain's active DKIM
// keys (RFC 6376, RFC 8463). Every message is dual-signed, Ed25519 and RSA,
// with relaxed/relaxed canonicalization and d= set to the sending domain, so
// DKIM aligns with the From: domain (docs/DELIVERABILITY.md §1). Private keys
// are stored sealed by the ports.KeyManager and are opened only for signing.
package dkim

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/x509"
	"errors"
	"fmt"

	"github.com/emersion/go-msgauth/dkim"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// SignedHeaders are the header fields covered by every signature. Fields that
// are absent are still listed, which prevents them from being added later.
// The fields a reader sees (From, To, Cc, Subject, Date, Message-ID,
// Reply-To) are listed twice: the second entry signs the absence of another
// copy (oversigning, RFC 6376 §8.15), so a second From or Subject cannot be
// prepended without breaking the signature.
//
// The signature timestamp t= is set by go-msgauth from the wall clock, not
// from the injected clock, so signatures are not byte-for-byte reproducible
// under a test clock; tests verify them instead of comparing them.
var SignedHeaders = []string{
	"From", "From", "To", "To", "Cc", "Cc", "Subject", "Subject", "Date", "Date",
	"Message-ID", "Message-ID", "MIME-Version", "Content-Type",
	"Reply-To", "Reply-To", "List-Unsubscribe", "List-Unsubscribe-Post",
}

// ErrNoActiveKey reports a domain without an active key of any algorithm.
// It matches model.ErrNotFound.
var ErrNoActiveKey = fmt.Errorf("dkim: no active signing key: %w", model.ErrNotFound)

// KeyLister lists a domain's DKIM keys (ports.DomainStore).
type KeyLister interface {
	// ListDKIMKeys returns the domain's keys.
	ListDKIMKeys(ctx context.Context, orgID model.OrgID, id model.DomainID) ([]model.DKIMKey, error)
}

// Signer signs messages for a tenant's domain.
type Signer struct {
	keys    KeyLister
	sealing ports.KeyManager
}

// NewSigner returns a signer reading keys from keys and opening them with
// sealing.
func NewSigner(keys KeyLister, sealing ports.KeyManager) *Signer {
	return &Signer{keys: keys, sealing: sealing}
}

// Sign returns msg with one DKIM-Signature field per active key prepended
// (Ed25519 first, then RSA). msg must use CRLF line endings. Errors:
// ErrNoActiveKey when the domain has no active key; model.ErrNotFound when
// the domain does not exist; model.ErrInvalid when a stored key is corrupt;
// model.ErrUnavailable when the key manager is down.
func (s *Signer) Sign(ctx context.Context, orgID model.OrgID, domain model.Domain, msg []byte) ([]byte, error) {
	keys, err := s.keys.ListDKIMKeys(ctx, orgID, domain.ID)
	if err != nil {
		return nil, fmt.Errorf("dkim: listing keys: %w", err)
	}
	active := activeKeys(keys)
	if len(active) == 0 {
		return nil, ErrNoActiveKey
	}
	var sigs bytes.Buffer
	for i := range active {
		sig, err := s.signOne(ctx, orgID, domain.Name, &active[i], msg)
		if err != nil {
			return nil, err
		}
		sigs.WriteString(sig)
	}
	out := make([]byte, 0, sigs.Len()+len(msg))
	out = append(out, sigs.Bytes()...)
	return append(out, msg...), nil
}

// activeKeys returns the newest active key of each algorithm, Ed25519 first.
func activeKeys(keys []model.DKIMKey) []model.DKIMKey {
	out := make([]model.DKIMKey, 0, 2)
	for _, alg := range []model.DKIMAlgorithm{model.DKIMEd25519SHA256, model.DKIMRSASHA256} {
		// Keys are ordered by CreatedAt; the last active one is the newest.
		for i := len(keys) - 1; i >= 0; i-- {
			if keys[i].Algorithm == alg && keys[i].Status == model.DKIMKeyActive {
				out = append(out, keys[i])
				break
			}
		}
	}
	return out
}

func (s *Signer) signOne(ctx context.Context, orgID model.OrgID, domainName string, k *model.DKIMKey, msg []byte) (string, error) {
	der, err := s.sealing.Decrypt(ctx, k.PrivateKeySealed, model.DKIMKeyAAD(orgID, k.DomainID, k.Selector, k.Algorithm))
	if err != nil {
		return "", fmt.Errorf("dkim: opening %s key: %w", k.Algorithm, err)
	}
	signer, err := parsePrivateKey(der, k.Algorithm)
	clear(der)
	if err != nil {
		return "", err
	}
	dkimSigner, err := dkim.NewSigner(&dkim.SignOptions{
		Domain:                 domainName,
		Selector:               k.Selector,
		Signer:                 signer,
		Hash:                   crypto.SHA256,
		HeaderCanonicalization: dkim.CanonicalizationRelaxed,
		BodyCanonicalization:   dkim.CanonicalizationRelaxed,
		HeaderKeys:             SignedHeaders,
	})
	if err != nil {
		return "", fmt.Errorf("dkim: signer: %w", err)
	}
	if _, err := dkimSigner.Write(msg); err != nil {
		return "", fmt.Errorf("dkim: hashing message: %w", err)
	}
	if err := dkimSigner.Close(); err != nil {
		return "", fmt.Errorf("dkim: signing: %w", err)
	}
	return dkimSigner.Signature(), nil
}

var errKeyType = errors.New("dkim: private key does not match its algorithm")

func parsePrivateKey(der []byte, alg model.DKIMAlgorithm) (crypto.Signer, error) {
	key, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, fmt.Errorf("dkim: parsing private key: %w: %w", model.ErrInvalid, err)
	}
	switch k := key.(type) {
	case ed25519.PrivateKey:
		if alg == model.DKIMEd25519SHA256 {
			return k, nil
		}
	case *rsa.PrivateKey:
		if alg == model.DKIMRSASHA256 {
			return k, nil
		}
	}
	return nil, fmt.Errorf("%w: %w", errKeyType, model.ErrInvalid)
}
