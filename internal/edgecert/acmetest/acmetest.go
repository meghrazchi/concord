// Package acmetest is an in-process ACME server (RFC 8555) for tests: enough
// of directory, nonce, account, order, authorization, HTTP-01 challenge,
// finalize and certificate download for golang.org/x/crypto/acme to complete
// an order, with a real CA that signs the CSR. It does not verify request
// signatures. The HTTP-01 check is a hook, so a test decides how the
// challenge host is reached.
package acmetest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Server is a fake ACME server.
type Server struct {
	// URL is the directory URL.
	URL string
	// Roots trust the certificates the server issues.
	Roots *x509.CertPool

	// CheckChallenge validates the HTTP-01 answer of host and token; the
	// server marks the authorization invalid when it returns false. It must
	// be set before the first order.
	CheckChallenge func(host, token string) bool
	// RateLimit makes new orders fail with the rateLimited problem.
	RateLimit bool
	// Unavailable makes every request fail with a 503.
	Unavailable bool
	// Reject makes every request whose path starts with it (for example
	// "/finalize/") fail with a 403 problem.
	Reject string
	// PreAuthorized makes authorizations start out valid (the CA already
	// trusts the account for the host).
	PreAuthorized bool
	// NoHTTP01 makes authorizations offer only a dns-01 challenge.
	NoHTTP01 bool
	// Lifetime is the validity of issued leaves (90 days by default).
	Lifetime time.Duration
	// Now is the time certificates are issued at (time.Now by default).
	Now func() time.Time

	srv    *httptest.Server
	caKey  *ecdsa.PrivateKey
	caCert *x509.Certificate
	caDER  []byte

	mu       sync.Mutex
	accounts int
	orders   map[string]*order
	orderSeq int
	issued   int
	hosts    []string
}

type order struct {
	host   string
	status string
	authz  string
	cert   []byte
}

// New starts a server and stops it when the test ends.
func New(t *testing.T) *Server {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Fake ACME CA"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(10 * 365 * 24 * time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	s := &Server{Roots: roots, caKey: caKey, caCert: caCert, caDER: der, orders: map[string]*order{}, Lifetime: 90 * 24 * time.Hour, Now: time.Now}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.srv.Close)
	s.URL = s.srv.URL + "/dir"
	return s
}

// Client returns the HTTP client of the server (the test server's own).
func (s *Server) Client() *http.Client { return s.srv.Client() }

// Issued is the number of certificates issued.
func (s *Server) Issued() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.issued
}

// Hosts are the hosts of the orders placed, in order.
func (s *Server) Hosts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.hosts...)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if s.Unavailable {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Replay-Nonce", "nonce-"+strconv.FormatInt(time.Now().UnixNano(), 10))
	if s.Reject != "" && strings.HasPrefix(r.URL.Path, s.Reject) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"type":"urn:ietf:params:acme:error:unauthorized","detail":"refused"}`)) //nolint:errcheck,gosec // test server: a failed write surfaces as a client error
		return
	}
	base := s.srv.URL
	switch {
	case r.URL.Path == "/dir":
		writeJSON(w, http.StatusOK, map[string]string{
			"newNonce": base + "/nonce", "newAccount": base + "/acct", "newOrder": base + "/order", "revokeCert": base + "/revoke", "keyChange": base + "/key",
		})
	case r.URL.Path == "/nonce":
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Path == "/acct":
		s.account(w)
	case r.URL.Path == "/order":
		s.newOrder(w, r)
	case strings.HasPrefix(r.URL.Path, "/authz/"):
		s.authorization(w, strings.TrimPrefix(r.URL.Path, "/authz/"))
	case strings.HasPrefix(r.URL.Path, "/chall/"):
		s.challenge(w, strings.TrimPrefix(r.URL.Path, "/chall/"))
	case strings.HasPrefix(r.URL.Path, "/finalize/"):
		s.finalize(w, r, strings.TrimPrefix(r.URL.Path, "/finalize/"))
	case strings.HasPrefix(r.URL.Path, "/cert/"):
		s.download(w, strings.TrimPrefix(r.URL.Path, "/cert/"))
	case strings.HasPrefix(r.URL.Path, "/order/"):
		s.pollOrder(w, strings.TrimPrefix(r.URL.Path, "/order/"))
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body) //nolint:errcheck,gosec // test server: a failed write surfaces as a client error
}

func (s *Server) account(w http.ResponseWriter) {
	s.mu.Lock()
	s.accounts++
	first := s.accounts == 1
	s.mu.Unlock()
	w.Header().Set("Location", s.srv.URL+"/acct/1")
	status := http.StatusOK
	if first {
		status = http.StatusCreated
	}
	writeJSON(w, status, map[string]any{"status": "valid"})
}

// payload decodes the JWS payload of a POST.
func payload(r *http.Request, into any) {
	var jws struct {
		Payload string `json:"payload"`
	}
	body, _ := io.ReadAll(r.Body) //nolint:errcheck,gosec // test server: a failed write surfaces as a client error
	if json.Unmarshal(body, &jws) != nil || jws.Payload == "" || into == nil {
		return
	}
	raw, err := base64.RawURLEncoding.DecodeString(jws.Payload)
	if err == nil {
		_ = json.Unmarshal(raw, into) //nolint:errcheck,gosec // test server: a failed write surfaces as a client error
	}
}

func (s *Server) orderJSON(id string, ord *order) map[string]any {
	body := map[string]any{
		"status": ord.status, "identifiers": []map[string]string{{"type": "dns", "value": ord.host}},
		"authorizations": []string{s.srv.URL + "/authz/" + id}, "finalize": s.srv.URL + "/finalize/" + id,
	}
	if ord.status == "valid" {
		body["certificate"] = s.srv.URL + "/cert/" + id
	}
	return body
}

func (s *Server) newOrder(w http.ResponseWriter, r *http.Request) {
	if s.RateLimit {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"type":"urn:ietf:params:acme:error:rateLimited","detail":"too many certificates already issued"}`)) //nolint:errcheck,gosec // test server: a failed write surfaces as a client error
		return
	}
	var req struct {
		Identifiers []struct{ Value string } `json:"identifiers"`
	}
	payload(r, &req)
	if len(req.Identifiers) != 1 {
		http.Error(w, "one identifier", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.orderSeq++
	id := strconv.Itoa(s.orderSeq)
	ord := &order{host: req.Identifiers[0].Value, status: "pending"}
	s.orders[id] = ord
	s.hosts = append(s.hosts, ord.host)
	body := s.orderJSON(id, ord)
	s.mu.Unlock()
	w.Header().Set("Location", s.srv.URL+"/order/"+id)
	writeJSON(w, http.StatusCreated, body)
}

func (s *Server) authorization(w http.ResponseWriter, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ord, ok := s.orders[id]
	if !ok {
		http.NotFound(w, nil)
		return
	}
	authzStatus := "pending"
	if s.PreAuthorized {
		ord.authz, ord.status = "valid", "ready"
	}
	switch ord.authz {
	case "valid", "invalid":
		authzStatus = ord.authz
	}
	challengeType := "http-01"
	if s.NoHTTP01 {
		challengeType = "dns-01"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": authzStatus, "identifier": map[string]string{"type": "dns", "value": ord.host},
		"challenges": []map[string]string{{"type": challengeType, "url": s.srv.URL + "/chall/" + id, "token": "token-" + id, "status": authzStatus}},
	})
}

func (s *Server) challenge(w http.ResponseWriter, id string) {
	s.mu.Lock()
	ord, ok := s.orders[id]
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, nil)
		return
	}
	valid := s.CheckChallenge != nil && s.CheckChallenge(ord.host, "token-"+id)
	s.mu.Lock()
	if valid {
		ord.authz, ord.status = "valid", "ready"
	} else {
		ord.authz, ord.status = "invalid", "invalid"
	}
	s.mu.Unlock()
	status := "valid"
	if !valid {
		status = "invalid"
	}
	writeJSON(w, http.StatusOK, map[string]string{"type": "http-01", "url": s.srv.URL + "/chall/" + id, "token": "token-" + id, "status": status})
}

func (s *Server) pollOrder(w http.ResponseWriter, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ord, ok := s.orders[id]
	if !ok {
		http.NotFound(w, nil)
		return
	}
	writeJSON(w, http.StatusOK, s.orderJSON(id, ord))
}

func (s *Server) finalize(w http.ResponseWriter, r *http.Request, id string) {
	var req struct {
		CSR string `json:"csr"`
	}
	payload(r, &req)
	der, err := base64.RawURLEncoding.DecodeString(req.CSR)
	csr, parseErr := x509.ParseCertificateRequest(der)
	s.mu.Lock()
	defer s.mu.Unlock()
	ord, ok := s.orders[id]
	if !ok || err != nil || parseErr != nil || ord.status != "ready" || len(csr.DNSNames) != 1 || csr.DNSNames[0] != ord.host {
		http.Error(w, "bad finalize", http.StatusForbidden)
		return
	}
	now := s.Now()
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(int64(100 + s.issued)), Subject: pkix.Name{CommonName: ord.host}, DNSNames: []string{ord.host},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(s.Lifetime), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, s.caCert, csr.PublicKey, s.caKey)
	if err != nil {
		http.Error(w, "sign", http.StatusInternalServerError)
		return
	}
	ord.cert = append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.caDER})...)
	ord.status = "valid"
	s.issued++
	writeJSON(w, http.StatusOK, s.orderJSON(id, ord))
}

func (s *Server) download(w http.ResponseWriter, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ord, ok := s.orders[id]
	if !ok || ord.cert == nil {
		http.NotFound(w, nil)
		return
	}
	w.Header().Set("Content-Type", "application/pem-certificate-chain")
	_, _ = w.Write(ord.cert) //nolint:errcheck,gosec // test server: a failed write surfaces as a client error
}
