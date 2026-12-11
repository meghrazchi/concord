package transit_test

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	fakeMount     = "transit"
	fakeKeyName   = "concord-kek"
	fakeAuthRole  = "concord-core"
	fakeLoginPath = "/v1/auth/kubernetes/login"
	fakeJWT       = "service-account-jwt"
)

// fakeTransit is an OpenBao Transit server: a versioned key, rotation, the
// Kubernetes auth login, and failure injection. Its key material is its own,
// so two fakes cannot open each other's wrapped keys.
type fakeTransit struct {
	srv *httptest.Server

	mu         sync.Mutex
	versions   [][]byte // versions[0] is v1
	token      string   // the only accepted client token
	leaseSecs  int
	logins     int
	requests   map[string]int   // path -> count
	bodies     []string         // every request body, to prove what is sent
	fail       map[string][]int // path -> statuses to answer before behaving
	delay      map[string]time.Duration
	badAnswers map[string]string // path -> raw body to answer with status 200
}

func newFakeTransit(t *testing.T) *fakeTransit {
	t.Helper()
	f := &fakeTransit{
		token: "tok-" + randomHex(t), leaseSecs: 3600,
		requests: map[string]int{}, fail: map[string][]int{},
		delay: map[string]time.Duration{}, badAnswers: map[string]string{},
	}
	f.rotate(t)
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func randomHex(t *testing.T) string {
	t.Helper()
	b := make([]byte, 8)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return hex.EncodeToString(b)
}

// rotate adds a new key version; new wraps use it, old ones still unwrap.
func (f *fakeTransit) rotate(t *testing.T) {
	t.Helper()
	key := make([]byte, 32)
	_, err := rand.Read(key)
	require.NoError(t, err)
	f.mu.Lock()
	f.versions = append(f.versions, key)
	f.mu.Unlock()
}

func (f *fakeTransit) failNext(path string, statuses ...int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[path] = append(f.fail[path], statuses...)
}

func (f *fakeTransit) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[path]
}

func (f *fakeTransit) loginCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logins
}

func (f *fakeTransit) allBodies() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.bodies, "\n")
}

// revokeToken makes the current client token invalid and issues a new one on
// the next login.
func (f *fakeTransit) revokeToken(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.token = "tok-" + randomHex(t)
}

func (f *fakeTransit) path(operation string) string {
	return "/v1/" + fakeMount + "/" + operation + "/" + fakeKeyName
}

func (f *fakeTransit) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests[r.URL.Path]++
	f.bodies = append(f.bodies, string(body))
	var status int
	if queue := f.fail[r.URL.Path]; len(queue) > 0 {
		status, f.fail[r.URL.Path] = queue[0], queue[1:]
	}
	delay := f.delay[r.URL.Path]
	bad := f.badAnswers[r.URL.Path]
	f.mu.Unlock()

	if delay > 0 {
		time.Sleep(delay)
	}
	if status != 0 {
		http.Error(w, `{"errors":["injected"]}`, status)
		return
	}
	if bad != "" {
		_, _ = io.WriteString(w, bad)
		return
	}
	switch r.URL.Path {
	case fakeLoginPath:
		f.login(w, body)
	case f.path("encrypt"), f.path("decrypt"):
		if r.Header.Get("X-Vault-Token") != f.currentToken() {
			http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
			return
		}
		f.transit(w, r.URL.Path == f.path("encrypt"), body)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeTransit) currentToken() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.token
}

func (f *fakeTransit) login(w http.ResponseWriter, body []byte) {
	var in struct {
		Role string `json:"role"`
		JWT  string `json:"jwt"`
	}
	_ = json.Unmarshal(body, &in)
	if in.Role != fakeAuthRole || in.JWT != fakeJWT {
		http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden)
		return
	}
	f.mu.Lock()
	f.logins++
	token, lease := f.token, f.leaseSecs
	f.mu.Unlock()
	writeJSON(w, map[string]any{"auth": map[string]any{"client_token": token, "lease_duration": lease}})
}

func (f *fakeTransit) transit(w http.ResponseWriter, encrypt bool, body []byte) {
	var in struct {
		Plaintext  string `json:"plaintext"`
		Ciphertext string `json:"ciphertext"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		http.Error(w, `{"errors":["bad json"]}`, http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if encrypt {
		plain, err := base64.StdEncoding.DecodeString(in.Plaintext)
		if err != nil {
			http.Error(w, `{"errors":["bad base64"]}`, http.StatusBadRequest)
			return
		}
		version := len(f.versions)
		writeJSON(w, map[string]any{"data": map[string]any{"ciphertext": fmt.Sprintf("vault:v%d:%s", version, seal(f.versions[version-1], plain))}})
		return
	}
	rest, ok := strings.CutPrefix(in.Ciphertext, "vault:v")
	versionText, sealed, ok2 := strings.Cut(rest, ":")
	version, err := strconv.Atoi(versionText)
	if !ok || !ok2 || err != nil || version < 1 || version > len(f.versions) {
		http.Error(w, `{"errors":["invalid ciphertext"]}`, http.StatusBadRequest)
		return
	}
	plain, err := open(f.versions[version-1], sealed)
	if err != nil {
		http.Error(w, `{"errors":["cipher: message authentication failed"]}`, http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]any{"data": map[string]any{"plaintext": base64.StdEncoding.EncodeToString(plain)}})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func seal(key, plain []byte) string {
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, gcm.NonceSize())
	_, _ = rand.Read(nonce)
	return base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, plain, nil))
}

func open(key []byte, sealed string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil {
		return nil, err
	}
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)
	if len(raw) < gcm.NonceSize() {
		return nil, io.ErrUnexpectedEOF
	}
	return gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
}

// pemOf encodes a DER certificate as a PEM block.
func pemOf(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}
