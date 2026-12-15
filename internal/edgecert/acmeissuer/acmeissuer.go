// Package acmeissuer is the edgecert.Issuer driver for any RFC 8555 ACME
// server (Let's Encrypt in production), built on golang.org/x/crypto/acme.
// It answers only HTTP-01 challenges: the customer host is a CNAME to the
// platform's edge, so the edge answers on port 80. DNS-01 would need the
// customer's zone and is not used.
//
// The HTTP-01 answer is stateless: the key authorization of a token is
// "token.thumbprint(account key)", so any edge replica holding the account
// key answers any replica's order, and no challenge state is shared.
package acmeissuer

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/acme"

	"github.com/meghrazchi/concord/internal/edgecert"
)

// rateLimitedProblem is the ACME problem type of a rate limit (RFC 8555 6.7).
const rateLimitedProblem = "urn:ietf:params:acme:error:rateLimited"

// Config configures an Issuer.
type Config struct {
	// DirectoryURL is the ACME directory.
	DirectoryURL string
	// Email is the optional account contact.
	Email string
	// AccountKey is the ACME account key. It comes from OpenBao through
	// ExternalSecrets, never from git, and is never logged.
	AccountKey crypto.Signer
	// HTTPClient talks to the ACME server (a default client when nil).
	HTTPClient *http.Client
	// OrderTimeout bounds one order (defaults to 2 minutes).
	OrderTimeout time.Duration
}

// Issuer implements edgecert.Issuer.
type Issuer struct {
	client       *acme.Client
	email        string
	orderTimeout time.Duration

	once sync.Mutex
	done bool
}

var _ edgecert.Issuer = (*Issuer)(nil)

// ParseAccountKey parses an ECDSA account key in PKCS#8 or SEC1 PEM.
func ParseAccountKey(pemText string) (crypto.Signer, error) {
	block, _ := pem.Decode([]byte(pemText))
	if block == nil {
		return nil, errors.New("acmeissuer: the account key is not PEM")
	}
	if parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if signer, ok := parsed.(*ecdsa.PrivateKey); ok {
			return signer, nil
		}
		return nil, errors.New("acmeissuer: the account key must be an ECDSA key")
	}
	key, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("acmeissuer: the account key does not parse")
	}
	return key, nil
}

// New returns an Issuer.
func New(cfg Config) (*Issuer, error) {
	if cfg.DirectoryURL == "" || cfg.AccountKey == nil {
		return nil, errors.New("acmeissuer: DirectoryURL and AccountKey are required")
	}
	if cfg.OrderTimeout <= 0 {
		cfg.OrderTimeout = 2 * time.Minute
	}
	return &Issuer{
		client: &acme.Client{DirectoryURL: cfg.DirectoryURL, Key: cfg.AccountKey, HTTPClient: cfg.HTTPClient, UserAgent: "concord-edge"},
		email:  cfg.Email, orderTimeout: cfg.OrderTimeout,
	}, nil
}

// KeyAuthorization implements edgecert.Issuer.
func (i *Issuer) KeyAuthorization(token string) (string, error) {
	answer, err := i.client.HTTP01ChallengeResponse(token)
	if err != nil {
		return "", fmt.Errorf("acmeissuer: key authorization: %w", err)
	}
	return answer, nil
}

// register creates the account once per process; an existing account is
// fine.
func (i *Issuer) register(ctx context.Context) error {
	i.once.Lock()
	defer i.once.Unlock()
	if i.done {
		return nil
	}
	account := &acme.Account{}
	if i.email != "" {
		account.Contact = []string{"mailto:" + i.email}
	}
	if _, err := i.client.Register(ctx, account, acme.AcceptTOS); err != nil && !errors.Is(err, acme.ErrAccountAlreadyExists) {
		return err //nolint:wrapcheck // classified by the caller
	}
	i.done = true
	return nil
}

// Obtain implements edgecert.Issuer: one order for exactly host.
func (i *Issuer) Obtain(ctx context.Context, host string) (edgecert.Bundle, error) {
	ctx, cancel := context.WithTimeout(ctx, i.orderTimeout)
	defer cancel()
	bundle, err := i.order(ctx, host)
	if err != nil {
		return edgecert.Bundle{}, &edgecert.IssueError{Class: classify(err), Err: err}
	}
	return bundle, nil
}

func (i *Issuer) order(ctx context.Context, host string) (edgecert.Bundle, error) {
	if err := i.register(ctx); err != nil {
		return edgecert.Bundle{}, err
	}
	order, err := i.client.AuthorizeOrder(ctx, acme.DomainIDs(host))
	if err != nil {
		return edgecert.Bundle{}, fmt.Errorf("new order: %w", err)
	}
	for _, authzURL := range order.AuthzURLs {
		if err := i.authorize(ctx, authzURL); err != nil {
			return edgecert.Bundle{}, err
		}
	}
	order, err = i.client.WaitOrder(ctx, order.URI)
	if err != nil {
		return edgecert.Bundle{}, fmt.Errorf("wait order: %w", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return edgecert.Bundle{}, fmt.Errorf("certificate key: %w", err)
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{DNSNames: []string{host}, Subject: pkix.Name{}}, key)
	if err != nil {
		return edgecert.Bundle{}, fmt.Errorf("csr: %w", err)
	}
	chain, _, err := i.client.CreateOrderCert(ctx, order.FinalizeURL, csr, true)
	if err != nil {
		return edgecert.Bundle{}, fmt.Errorf("finalize: %w", err)
	}
	return bundleOf(chain, key)
}

// authorize answers the HTTP-01 challenge of one authorization.
func (i *Issuer) authorize(ctx context.Context, authzURL string) error {
	authz, err := i.client.GetAuthorization(ctx, authzURL)
	if err != nil {
		return fmt.Errorf("get authorization: %w", err)
	}
	if authz.Status == acme.StatusValid {
		return nil
	}
	for _, challenge := range authz.Challenges {
		if challenge.Type != "http-01" {
			continue
		}
		if _, err := i.client.Accept(ctx, challenge); err != nil {
			return fmt.Errorf("accept challenge: %w", err)
		}
		if _, err := i.client.WaitAuthorization(ctx, authz.URI); err != nil {
			return fmt.Errorf("wait authorization: %w", err)
		}
		return nil
	}
	return errors.New("the server offered no http-01 challenge")
}

func bundleOf(chain [][]byte, key *ecdsa.PrivateKey) (edgecert.Bundle, error) {
	if len(chain) == 0 {
		return edgecert.Bundle{}, errors.New("the server returned no certificate")
	}
	var chainPEM strings.Builder
	for _, der := range chain {
		if err := pem.Encode(&chainPEM, &pem.Block{Type: "CERTIFICATE", Bytes: der}); err != nil {
			return edgecert.Bundle{}, fmt.Errorf("encode chain: %w", err)
		}
	}
	leaf, err := x509.ParseCertificate(chain[0])
	if err != nil {
		return edgecert.Bundle{}, fmt.Errorf("leaf: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return edgecert.Bundle{}, fmt.Errorf("encode key: %w", err)
	}
	return edgecert.Bundle{
		ChainPEM: chainPEM.String(),
		KeyPEM:   string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})),
		NotAfter: leaf.NotAfter,
	}, nil
}

// classify maps an ACME failure to the core's fixed classes.
func classify(err error) edgecert.FailureClass {
	var problem *acme.Error
	var authz *acme.AuthorizationError
	var orderErr *acme.OrderError
	switch {
	case errors.As(err, &problem) && (problem.ProblemType == rateLimitedProblem || problem.StatusCode == http.StatusTooManyRequests):
		return edgecert.FailureACMERateLimited
	case errors.As(err, &authz), errors.As(err, &orderErr):
		return edgecert.FailureChallenge
	case errors.As(err, &problem) && problem.StatusCode >= http.StatusInternalServerError, errors.Is(err, context.DeadlineExceeded):
		return edgecert.FailureACMEUnavailable
	case errors.As(err, &problem):
		return edgecert.FailureChallenge
	default:
		return edgecert.FailureACMEUnavailable
	}
}
