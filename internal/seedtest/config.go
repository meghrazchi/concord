package seedtest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
)

// defaultIMAPPort is IMAP over implicit TLS (RFC 8314).
const defaultIMAPPort = 993

// maxConfigBytes bounds a credentials document.
const maxConfigBytes = 64 << 10

// nameShape is the shape of a seed or pool name: it appears in the report,
// in subjects and in the tag, so it is restricted to safe characters.
var nameShape = regexp.MustCompile(`^[a-z0-9][a-z0-9_]{0,31}$`)

// Seed is one seed mailbox at a mailbox provider.
type Seed struct {
	// Name labels the seed in the report (for example "gmail"); it is not
	// the address.
	Name string
	// Address is where the test message is sent.
	Address string
	// IMAPAddress is host:port of the IMAP server (implicit TLS).
	IMAPAddress string
	// Username and Password sign in over IMAP. The password is never
	// printed: Seed formats without it.
	Username string
	Password string
	// AuthservID, when set, restricts the Authentication-Results headers
	// that count to the ones this provider wrote (for example
	// "mx.google.com").
	AuthservID string
}

// String formats the seed without its credentials, so a stray %v or %+v in a
// log line or an error cannot leak them.
func (s Seed) String() string { return "seed " + s.Name }

// GoString formats the seed like String for %#v.
func (s Seed) GoString() string { return s.String() }

// seedAccountJSON is one element of the SEED_IMAP_CREDENTIALS secret.
type seedAccountJSON struct {
	Name       string `json:"name"`
	Host       string `json:"host"`
	Port       int    `json:"port"`
	User       string `json:"user"`
	Password   string `json:"password"`
	Address    string `json:"address"`
	AuthservID string `json:"authserv_id"`
}

// errBadJSON is what a malformed secret reports: the decoder's own message
// could quote part of the document.
var errBadJSON = errors.New("is not valid JSON of the documented shape")

// decodeStrict decodes one JSON document into target and refuses unknown
// fields and trailing data.
func decodeStrict(raw string, target any) error {
	if len(raw) > maxConfigBytes {
		return errors.New("is larger than 64 KiB")
	}
	decoder := json.NewDecoder(bytes.NewReader([]byte(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil || decoder.More() {
		return errBadJSON
	}
	return nil
}

// ParseSeeds reads the seed accounts from the JSON array of the
// SEED_IMAP_CREDENTIALS secret:
//
//	[{"name":"gmail","host":"imap.gmail.com","port":993,
//	  "user":"seed@gmail.com","password":"<app password>"}]
//
// "port" defaults to 993, "address" (the recipient) to "user", and
// "authserv_id" is optional. Errors name the element, never its values.
func ParseSeeds(raw string) ([]Seed, error) {
	var accounts []seedAccountJSON
	if err := decodeStrict(raw, &accounts); err != nil {
		return nil, fmt.Errorf("seed IMAP credentials %w", err)
	}
	if len(accounts) == 0 {
		return nil, errors.New("seed IMAP credentials: no accounts")
	}
	seeds := make([]Seed, 0, len(accounts))
	names := make(map[string]bool, len(accounts))
	for index, account := range accounts {
		seed, err := account.toSeed()
		if err != nil {
			return nil, fmt.Errorf("seed IMAP credentials: account %d: %w", index, err)
		}
		if names[seed.Name] {
			return nil, fmt.Errorf("seed IMAP credentials: account %d: name %q is used twice", index, seed.Name)
		}
		names[seed.Name] = true
		seeds = append(seeds, seed)
	}
	return seeds, nil
}

func (a seedAccountJSON) toSeed() (Seed, error) {
	if !nameShape.MatchString(a.Name) {
		return Seed{}, errors.New("name must be 1 to 32 characters of a-z, 0-9 and _")
	}
	port := a.Port
	if port == 0 {
		port = defaultIMAPPort
	}
	if port < 1 || port > 65535 || a.Host == "" || strings.ContainsAny(a.Host, " /@:") {
		return Seed{}, errors.New("host must be a bare host name and port a number from 1 to 65535")
	}
	if a.User == "" || a.Password == "" {
		return Seed{}, errors.New("user and password are required")
	}
	address := a.Address
	if address == "" {
		address = a.User
	}
	if !strings.Contains(address, "@") || strings.ContainsAny(address, " <>\r\n") {
		return Seed{}, errors.New("address (or user, when address is empty) must be an email address")
	}
	return Seed{
		Name:        a.Name,
		Address:     address,
		IMAPAddress: net.JoinHostPort(a.Host, strconv.Itoa(port)),
		Username:    a.User,
		Password:    a.Password,
		AuthservID:  strings.ToLower(a.AuthservID),
	}, nil
}

// SubmissionCredential signs in to SMTP submission as the sender of one pool.
type SubmissionCredential struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// String formats the credential without its password.
func (c SubmissionCredential) String() string { return "submission credential" }

// GoString formats the credential like String for %#v.
func (c SubmissionCredential) GoString() string { return c.String() }

// ParseSubmissionCredentials reads the JSON object of the
// SEED_SMTP_CREDENTIALS secret: pool name to credential, for example
//
//	{"tx":{"username":"concord_smtp_a1","password":"..."},"mkt":{...}}
//
// Each pool is sent by its own credential because the sending organization
// decides the pool (docs/DELIVERABILITY.md §4.1).
func ParseSubmissionCredentials(raw string) (map[string]SubmissionCredential, error) {
	var credentials map[string]SubmissionCredential
	if err := decodeStrict(raw, &credentials); err != nil {
		return nil, fmt.Errorf("seed SMTP credentials %w", err)
	}
	for pool, credential := range credentials {
		if !nameShape.MatchString(pool) {
			return nil, errors.New("seed SMTP credentials: a pool name must be 1 to 32 characters of a-z, 0-9 and _")
		}
		if credential.Username == "" || credential.Password == "" {
			return nil, fmt.Errorf("seed SMTP credentials: pool %q needs a username and a password", pool)
		}
	}
	return credentials, nil
}
