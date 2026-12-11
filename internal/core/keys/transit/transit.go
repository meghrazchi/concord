// Package transit is the "transit" driver of ports.KeyManager: envelope
// encryption whose key encryption key never leaves OpenBao
// (CONCORD_KEYS_DRIVER=transit, ADR-011, ADR-022). Each Encrypt draws a fresh
// 256-bit data key locally, seals the plaintext with AES-256-GCM under it,
// and asks the OpenBao Transit engine to wrap the data key
// (POST /v1/<mount>/encrypt/<key>). Payloads never go to OpenBao, only data
// keys. Decrypt asks Transit to unwrap the data key
// (POST /v1/<mount>/decrypt/<key>) and opens the payload locally.
//
// Rotating the Transit key in OpenBao needs no rewrite: the wrapped key
// carries the key version ("vault:v2:..."), so old ciphertexts keep opening
// while new ones use the latest version.
//
// Ciphertext layout (format version 2):
//
//	format(1) || wrappedLen(2, big endian) || wrapped || nonce(12) || sealed(len(plaintext)+16)
//
// wrapped is the Transit ciphertext string ("vault:v1:<base64>"). The
// plaintext is sealed under the data key with the header (format ||
// wrappedLen || wrapped) followed by the caller's associated data as the
// AES-GCM associated data, so a ciphertext is bound to its wrapped key and
// to its owner. The Transit key is not a derived key: the binding to the
// owner is the associated data of the local seal, as in the local driver.
//
// Migration: format 1 is the local driver's layout. When a read-only legacy
// keyring is configured (Config.Legacy), Decrypt opens format 1 ciphertexts
// with it, so switching from local to transit needs no rewrite; every new
// ciphertext is format 2.
//
// There is no data key cache: each Decrypt makes one Transit call. See
// docs/OPERATIONS.md for the call volume.
package transit

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strings"
	"time"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// Name is the driver name used in CONCORD_KEYS_DRIVER.
const Name = "transit"

// Defaults of Config.
const (
	DefaultMount       = "transit"
	DefaultAuthMount   = "kubernetes"
	DefaultJWTPath     = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	DefaultTimeout     = 5 * time.Second
	DefaultMaxAttempts = 3
	DefaultBackoff     = 100 * time.Millisecond
	maxAttemptsLimit   = 10
)

const (
	formatLocal   = 1 // the local driver's layout, read through Config.Legacy
	formatTransit = 2
	keySize       = 32
	nonceSize     = 12
	lengthSize    = 2
	versionPrefix = "vault:v"
	// maxWrappedLen bounds the wrapped key read from a ciphertext.
	maxWrappedLen = 1024
)

// ErrConfig is returned for an invalid Config. Its messages never contain
// tokens.
var ErrConfig = errors.New("keys transit: invalid configuration")

var (
	mountPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+(/[A-Za-z0-9_-]+)*$`)
	namePattern  = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// Config configures the driver.
type Config struct {
	// Address is the OpenBao base URL, https://openbao.platform.svc:8200.
	Address string
	// Mount is the path of the Transit engine (default "transit").
	Mount string
	// KeyName is the Transit key that wraps data keys.
	KeyName string
	// AuthRole is the Kubernetes auth role to log in as. Required unless
	// StaticToken is set.
	AuthRole string
	// AuthMount is the Kubernetes auth mount (default "kubernetes").
	AuthMount string
	// JWTPath is the service account token file (default the standard
	// path).
	JWTPath string
	// StaticToken is an OpenBao token used as is: for development and
	// tests, refused in production by the composition root. Never logged.
	StaticToken string
	// CAFile is an extra PEM bundle of certificate authorities (the
	// platform's internal CA) added to the system roots.
	CAFile string
	// Timeout bounds one HTTP attempt (default 5s).
	Timeout time.Duration
	// MaxAttempts bounds the attempts of one request, 1 to 10 (default 3).
	MaxAttempts int
	// RetryBackoff is the first delay between attempts; it doubles each
	// time (default 100ms).
	RetryBackoff time.Duration
	// Legacy opens format 1 ciphertexts sealed by the local driver while
	// migrating. Nil refuses them. It never encrypts.
	Legacy ports.KeyManager
}

// KeyManager implements ports.KeyManager over OpenBao Transit. It is safe for
// concurrent use.
type KeyManager struct {
	client      *client
	encryptPath string
	decryptPath string
	legacy      ports.KeyManager
	rand        io.Reader
}

var _ ports.KeyManager = (*KeyManager)(nil)

// New validates cfg and returns a key manager. It does not connect: the
// first request logs in. meter records request metrics (nil records nothing).
func New(cfg Config, meter metric.Meter) (*KeyManager, error) {
	cfg = cfg.withDefaults()
	base, err := cfg.parse()
	if err != nil {
		return nil, err
	}
	httpClient, err := newHTTPClient(cfg.CAFile, cfg.Timeout)
	if err != nil {
		return nil, err
	}
	if meter == nil {
		meter = noop.NewMeterProvider().Meter("keys")
	}
	duration, err := meter.Float64Histogram("concord_keys_transit_request_duration_seconds",
		metric.WithDescription("Duration of one request to OpenBao by the transit key manager, by operation (login, encrypt, decrypt) and outcome."),
		metric.WithUnit("s"))
	if err != nil {
		return nil, fmt.Errorf("keys transit: metric: %w", err)
	}
	c := &client{
		base: base, http: httpClient, maxAttempts: cfg.MaxAttempts, backoff: cfg.RetryBackoff,
		duration: duration, now: time.Now,
	}
	c.tokens = &tokenSource{static: cfg.StaticToken, now: time.Now}
	if cfg.StaticToken == "" {
		c.tokens.login = c.kubernetesLogin(cfg.AuthMount, cfg.AuthRole, cfg.JWTPath)
	}
	return &KeyManager{
		client:      c,
		encryptPath: "/v1/" + cfg.Mount + "/encrypt/" + cfg.KeyName,
		decryptPath: "/v1/" + cfg.Mount + "/decrypt/" + cfg.KeyName,
		legacy:      cfg.Legacy,
		rand:        rand.Reader,
	}, nil
}

func (c Config) withDefaults() Config {
	c.Address = strings.TrimSpace(c.Address)
	if c.Mount = strings.Trim(strings.TrimSpace(c.Mount), "/"); c.Mount == "" {
		c.Mount = DefaultMount
	}
	if c.AuthMount = strings.Trim(strings.TrimSpace(c.AuthMount), "/"); c.AuthMount == "" {
		c.AuthMount = DefaultAuthMount
	}
	if c.JWTPath == "" {
		c.JWTPath = DefaultJWTPath
	}
	if c.Timeout == 0 {
		c.Timeout = DefaultTimeout
	}
	if c.MaxAttempts == 0 {
		c.MaxAttempts = DefaultMaxAttempts
	}
	if c.RetryBackoff == 0 {
		c.RetryBackoff = DefaultBackoff
	}
	return c
}

// Validate reports a configuration error without contacting OpenBao.
func (c Config) Validate() error {
	_, err := c.withDefaults().parse()
	return err
}

// parse checks the (defaulted) configuration and returns the OpenBao URL.
func (c Config) parse() (*url.URL, error) {
	u, err := url.Parse(c.Address)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return nil, fmt.Errorf("%w: address must be an http(s) URL without credentials", ErrConfig)
	}
	return u, c.checkFields()
}

func (c Config) checkFields() error {
	switch {
	case !mountPattern.MatchString(c.Mount):
		return fmt.Errorf("%w: mount must be a path of letters, digits, '_' and '-'", ErrConfig)
	case !namePattern.MatchString(c.KeyName):
		return fmt.Errorf("%w: key name must contain letters, digits, '_' and '-' only", ErrConfig)
	case c.StaticToken == "" && strings.TrimSpace(c.AuthRole) == "":
		return fmt.Errorf("%w: an auth role or a static token is required", ErrConfig)
	case !namePattern.MatchString(c.AuthMount):
		return fmt.Errorf("%w: auth mount must contain letters, digits, '_' and '-' only", ErrConfig)
	case c.Timeout < 0 || c.RetryBackoff < 0:
		return fmt.Errorf("%w: timeout and retry backoff must be positive", ErrConfig)
	case c.MaxAttempts < 1 || c.MaxAttempts > maxAttemptsLimit:
		return fmt.Errorf("%w: max attempts must be 1 to %d", ErrConfig, maxAttemptsLimit)
	}
	return nil
}

type transitRequest struct {
	Plaintext  string `json:"plaintext,omitempty"`
	Ciphertext string `json:"ciphertext,omitempty"`
}

type transitAnswer struct {
	Data struct {
		Ciphertext string `json:"ciphertext"`
		Plaintext  string `json:"plaintext"`
	} `json:"data"`
}

// Encrypt implements ports.KeyManager.
func (k *KeyManager) Encrypt(ctx context.Context, plaintext, associatedData []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("keys transit: %w", err)
	}
	if len(plaintext) > ports.MaxKeyPlaintextBytes {
		return nil, model.Invalid("plaintext", "must be at most 64 KiB")
	}
	random := make([]byte, keySize+nonceSize)
	if _, err := io.ReadFull(k.rand, random); err != nil {
		return nil, fmt.Errorf("keys transit: randomness: %w", err)
	}
	dek, nonce := random[:keySize], random[keySize:]
	defer clear(random)

	var answer transitAnswer
	if err := k.client.authorized(ctx, "encrypt", k.encryptPath,
		transitRequest{Plaintext: base64.StdEncoding.EncodeToString(dek)}, &answer); err != nil {
		return nil, unavailable(ctx, err)
	}
	wrapped := answer.Data.Ciphertext
	if !strings.HasPrefix(wrapped, versionPrefix) || len(wrapped) > maxWrappedLen {
		return nil, fmt.Errorf("%w: keys transit: encrypt: %w", model.ErrUnavailable, errInvalidAnswer)
	}
	data, err := newGCM(dek)
	if err != nil {
		return nil, err
	}
	hdr := header(wrapped)
	out := make([]byte, 0, len(hdr)+nonceSize+len(plaintext)+data.Overhead())
	out = append(out, hdr...)
	out = append(out, nonce...)
	return data.Seal(out, nonce, plaintext, sealAAD(hdr, associatedData)), nil
}

// Decrypt implements ports.KeyManager.
func (k *KeyManager) Decrypt(ctx context.Context, ciphertext, associatedData []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("keys transit: %w", err)
	}
	bad := model.Invalid("ciphertext", "corrupt, sealed by another key, or bound to other associated data")
	if len(ciphertext) == 0 {
		return nil, bad
	}
	switch ciphertext[0] {
	case formatLocal:
		if k.legacy == nil {
			return nil, bad
		}
		plaintext, err := k.legacy.Decrypt(ctx, ciphertext, associatedData)
		if err != nil {
			return nil, fmt.Errorf("keys transit: legacy keyring: %w", err)
		}
		return plaintext, nil
	case formatTransit:
		return k.decryptTransit(ctx, ciphertext, associatedData, bad)
	}
	return nil, bad
}

func (k *KeyManager) decryptTransit(ctx context.Context, ciphertext, associatedData []byte, bad error) ([]byte, error) {
	if len(ciphertext) < 1+lengthSize {
		return nil, bad
	}
	wrappedLen := int(binary.BigEndian.Uint16(ciphertext[1 : 1+lengthSize]))
	hdrLen := 1 + lengthSize + wrappedLen
	if wrappedLen == 0 || wrappedLen > maxWrappedLen || len(ciphertext) < hdrLen+nonceSize+aeadTagSize {
		return nil, bad
	}
	hdr := ciphertext[:hdrLen]
	wrapped := string(ciphertext[1+lengthSize : hdrLen])
	if !strings.HasPrefix(wrapped, versionPrefix) {
		return nil, bad
	}

	var answer transitAnswer
	if err := k.client.authorized(ctx, "decrypt", k.decryptPath, transitRequest{Ciphertext: wrapped}, &answer); err != nil {
		var status *statusError
		if errors.As(err, &status) && status.status == 400 {
			return nil, bad // Transit rejected the wrapped key: corrupt or another key
		}
		return nil, unavailable(ctx, err)
	}
	dek, err := base64.StdEncoding.DecodeString(answer.Data.Plaintext)
	defer clear(dek)
	if err != nil || len(dek) != keySize {
		return nil, fmt.Errorf("%w: keys transit: decrypt: %w", model.ErrUnavailable, errInvalidAnswer)
	}
	data, err := newGCM(dek)
	if err != nil {
		return nil, err
	}
	nonce := ciphertext[hdrLen : hdrLen+nonceSize]
	plaintext, err := data.Open(nil, nonce, ciphertext[hdrLen+nonceSize:], sealAAD(hdr, associatedData))
	if err != nil {
		return nil, bad
	}
	if plaintext == nil {
		plaintext = []byte{}
	}
	return plaintext, nil
}

// unavailable maps a failed OpenBao call to ports.ErrUnavailable. A request
// the caller canceled keeps its own error.
func unavailable(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("keys transit: %w", ctxErr)
	}
	return fmt.Errorf("%w: %w", model.ErrUnavailable, err)
}

const aeadTagSize = 16

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("keys transit: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("keys transit: %w", err)
	}
	return gcm, nil
}

func header(wrapped string) []byte {
	hdr := make([]byte, 0, 1+lengthSize+len(wrapped))
	hdr = append(hdr, formatTransit)
	hdr = binary.BigEndian.AppendUint16(hdr, uint16(len(wrapped))) //nolint:gosec // G115: bounded by maxWrappedLen (1024)
	return append(hdr, wrapped...)
}

// sealAAD binds the payload to its header (so to the wrapped data key) and
// to the caller's associated data.
func sealAAD(hdr, associatedData []byte) []byte {
	aad := make([]byte, 0, len(hdr)+len(associatedData))
	aad = append(aad, hdr...)
	return append(aad, associatedData...)
}
