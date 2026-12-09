package smtpd

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"sync"
	"time"

	"github.com/meghrazchi/concord/internal/platform/clock"
)

// NewTLSConfig returns the listener TLS configuration: TLS 1.2 minimum (1.3
// preferred by the Go defaults) with certificates from getCert.
func NewTLSConfig(getCert func(*tls.ClientHelloInfo) (*tls.Certificate, error)) *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: getCert,
	}
}

// CertReloader serves a certificate from PEM files and reloads it when either
// file changes (modification time or size), checking at most once per
// interval. A failed reload keeps the previous certificate, so a half-written
// renewal never breaks the listener. It is safe for concurrent use.
type CertReloader struct {
	certFile, keyFile string
	clock             clock.Clock
	interval          time.Duration
	log               *slog.Logger

	mu      sync.Mutex
	cert    *tls.Certificate
	stamp   fileStamp
	checked time.Time
}

type fileStamp struct {
	certMod, keyMod   time.Time
	certSize, keySize int64
}

// NewCertReloader loads certFile and keyFile and returns a reloader that
// re-checks them every interval (30 s when non-positive).
func NewCertReloader(certFile, keyFile string, clk clock.Clock, interval time.Duration, log *slog.Logger) (*CertReloader, error) {
	if clk == nil {
		clk = clock.Real{}
	}
	if interval <= 0 {
		interval = 30 * time.Second
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	r := &CertReloader{certFile: certFile, keyFile: keyFile, clock: clk, interval: interval, log: log}
	stamp, err := r.statFiles()
	if err != nil {
		return nil, err
	}
	if err := r.load(stamp); err != nil {
		return nil, err
	}
	r.checked = clk.Now()
	return r, nil
}

// GetCertificate implements tls.Config.GetCertificate.
func (r *CertReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if now := r.clock.Now(); now.Sub(r.checked) >= r.interval {
		r.checked = now
		stamp, err := r.statFiles()
		switch {
		case err != nil:
			r.log.Warn("tls certificate check failed, keeping the current certificate", "error", err)
		case stamp != r.stamp:
			if err := r.load(stamp); err != nil {
				r.log.Warn("tls certificate reload failed, keeping the current certificate", "error", err)
			} else {
				r.log.Info("tls certificate reloaded")
			}
		}
	}
	return r.cert, nil
}

func (r *CertReloader) statFiles() (fileStamp, error) {
	ci, err := os.Stat(r.certFile)
	if err != nil {
		return fileStamp{}, fmt.Errorf("smtpd: stat tls certificate: %w", err)
	}
	ki, err := os.Stat(r.keyFile)
	if err != nil {
		return fileStamp{}, fmt.Errorf("smtpd: stat tls key: %w", err)
	}
	return fileStamp{certMod: ci.ModTime(), keyMod: ki.ModTime(), certSize: ci.Size(), keySize: ki.Size()}, nil
}

// load parses the key pair; r.mu must be held (or r unpublished).
func (r *CertReloader) load(stamp fileStamp) error {
	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return fmt.Errorf("smtpd: load tls key pair: %w", err)
	}
	r.cert, r.stamp = &cert, stamp
	return nil
}

// SelfSignedCertificate returns an ephemeral ECDSA P-256 certificate for
// hostname valid from an hour before now for seven days. It is only used in
// dev when no certificate is configured.
func SelfSignedCertificate(hostname string, now time.Time) (tls.Certificate, error) {
	if hostname == "" {
		return tls.Certificate{}, errors.New("smtpd: self-signed certificate needs a hostname")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("smtpd: generate key: %w", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(now.UnixNano()),
		Subject:      pkix.Name{CommonName: hostname},
		DNSNames:     []string{hostname},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(7 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("smtpd: create certificate: %w", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}
