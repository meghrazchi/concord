// Package imaptest starts an in-process IMAP server (go-imap's in-memory
// server) for tests of code that talks IMAP. The server listens on a free
// 127.0.0.1 port for the length of the test.
package imaptest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

// Server is a running in-memory IMAP server with one account.
type Server struct {
	// Address is host:port of the listener.
	Address string
	// ClientTLS trusts the server's certificate (set when the server uses
	// TLS, nil otherwise).
	ClientTLS *tls.Config
	// User is the account; tests may create folders on it directly.
	User *imapmemserver.User

	serverTLS *tls.Config
}

// Options configures Start.
type Options struct {
	Username string
	Password string
	// TLS makes the listener speak implicit TLS with a throwaway
	// certificate for 127.0.0.1.
	TLS bool
	// ShareCertificate, with TLS, reuses the certificate of another server,
	// so one client configuration trusts both.
	ShareCertificate *Server
	// Folders are created on the account besides INBOX.
	Folders []string
}

// ServerTLS is the server's TLS configuration (nil without TLS), for tests
// that run another TLS server, such as SMTP submission, with the same
// throwaway certificate that ClientTLS trusts.
func (s *Server) ServerTLS() *tls.Config { return s.serverTLS }

// Start runs a server until the test ends.
func Start(tb testing.TB, options Options) *Server {
	tb.Helper()
	memory := imapmemserver.New()
	user := imapmemserver.NewUser(options.Username, options.Password)
	for _, folder := range append([]string{"INBOX"}, options.Folders...) {
		if err := user.Create(folder, nil); err != nil {
			tb.Fatalf("create folder %q: %v", folder, err)
		}
	}
	memory.AddUser(user)

	server := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return memory.NewSession(), nil, nil
		},
		InsecureAuth: true,
		Logger:       silentLogger{},
	})
	listener, err := (&net.ListenConfig{}).Listen(tb.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("listen: %v", err)
	}
	result := &Server{Address: listener.Addr().String(), User: user}
	if options.TLS {
		result.serverTLS, result.ClientTLS = certificates(tb)
		if options.ShareCertificate != nil {
			result.serverTLS, result.ClientTLS = options.ShareCertificate.serverTLS, options.ShareCertificate.ClientTLS
		}
		listener = tls.NewListener(listener, result.serverTLS)
	}
	serveReturned := make(chan struct{})
	go func() {
		defer close(serveReturned)
		ignore(server.Serve(listener)) // Serve returns once the listener is closed
	}()
	// go-imap's Close waits on a WaitGroup that Serve adds to after it
	// starts; closing the server before Serve reaches that Add is a data
	// race. Stop Serve through its listener and wait for it to return
	// first, then Close only drops the open connections.
	tb.Cleanup(func() {
		ignore(listener.Close())
		<-serveReturned
		ignore(server.Close()) // a close error at test end changes nothing
	})
	return result
}

// certificates makes a self-signed certificate for 127.0.0.1 and the client
// configuration that trusts it.
func certificates(tb testing.TB) (serverConfig, clientConfig *tls.Config) {
	tb.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		tb.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "imaptest"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		tb.Fatalf("create certificate: %v", err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		tb.Fatalf("parse certificate: %v", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(certificate)
	serverConfig = &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	}
	clientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	return serverConfig, clientConfig
}

// silentLogger drops the server's log lines: tests provoke protocol and TLS
// errors on purpose.
type silentLogger struct{}

func (silentLogger) Printf(string, ...any) {}

// ignore drops an error that nothing can be done about; the call site says
// why.
func ignore(error) {}
