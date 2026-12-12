package certificate

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Bounds of what the core accepts from the edge.
const (
	maxChainPEM = 64 << 10
	maxKeyPEM   = 16 << 10
	maxChain    = 5
	clockSkew   = 5 * time.Minute
)

func invalidCertificate(why string) error {
	return fmt.Errorf("certificate: %w", model.Invalid("certificate", why))
}

// ParseIssued checks that chainPEM and keyPEM are one certificate chain and
// its private key for exactly host, valid at now with at least
// MinRemainingValidity left, and returns the leaf. The leaf must name host
// as its only DNS name (no wildcard, no other name), be no CA and allow
// server authentication; the key must match it. The core does not check the
// chain against roots: the edge's ACME client already trusted the ACME
// server, and what matters here is that a stored certificate cannot serve
// another host.
func ParseIssued(host, chainPEM, keyPEM string, now time.Time) (*x509.Certificate, error) {
	if chainPEM == "" || len(chainPEM) > maxChainPEM || keyPEM == "" || len(keyPEM) > maxKeyPEM {
		return nil, invalidCertificate("the chain or the key is empty or too large")
	}
	pair, err := tls.X509KeyPair([]byte(chainPEM), []byte(keyPEM))
	if err != nil {
		return nil, invalidCertificate("the chain and the key do not form a key pair")
	}
	if len(pair.Certificate) > maxChain {
		return nil, invalidCertificate("the chain is too long")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, invalidCertificate("the leaf certificate is malformed")
	}
	if block, _ := pem.Decode([]byte(chainPEM)); block == nil || block.Type != "CERTIFICATE" {
		return nil, invalidCertificate("the chain must start with the leaf certificate")
	}
	if why := leafProblem(leaf, host, now); why != "" {
		return nil, invalidCertificate(why)
	}
	return leaf, nil
}

func allowsServerAuth(leaf *x509.Certificate) bool {
	if len(leaf.ExtKeyUsage) == 0 {
		return true
	}
	for _, usage := range leaf.ExtKeyUsage {
		if usage == x509.ExtKeyUsageServerAuth || usage == x509.ExtKeyUsageAny {
			return true
		}
	}
	return false
}

// leafProblem says why leaf may not serve host at now, or returns "".
func leafProblem(leaf *x509.Certificate, host string, now time.Time) string {
	switch {
	case len(leaf.DNSNames) != 1 || leaf.DNSNames[0] != host || len(leaf.IPAddresses) != 0 || len(leaf.EmailAddresses) != 0 || len(leaf.URIs) != 0:
		return "the leaf must name exactly the host"
	case leaf.IsCA:
		return "the leaf must not be a CA"
	case !allowsServerAuth(leaf):
		return "the leaf must allow server authentication"
	case now.Add(clockSkew).Before(leaf.NotBefore):
		return "the leaf is not valid yet"
	case leaf.NotAfter.Before(now.Add(MinRemainingValidity)):
		return "the leaf expires too soon"
	}
	return ""
}
