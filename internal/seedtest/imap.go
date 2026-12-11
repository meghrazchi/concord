package seedtest

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/textproto"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// defaultDialTimeout bounds the TCP connect and the TLS handshake.
const defaultDialTimeout = 30 * time.Second

// IMAPDialer opens seed mailboxes over IMAP with implicit TLS (RFC 8314);
// there is no plaintext mode.
type IMAPDialer struct {
	// TLSConfig overrides the default (TLS 1.2 or later, system roots);
	// tests trust a private CA.
	TLSConfig   *tls.Config
	DialTimeout time.Duration
}

// Open connects to the seed's IMAP server and signs in. Errors never
// contain the password.
func (d IMAPDialer) Open(ctx context.Context, seed Seed) (Mailbox, error) {
	timeout := d.DialTimeout
	if timeout <= 0 {
		timeout = defaultDialTimeout
	}
	host, _, err := net.SplitHostPort(seed.IMAPAddress)
	if err != nil {
		return nil, fmt.Errorf("%s: IMAP address is not host:port", seed.Name)
	}
	dialer := net.Dialer{Timeout: timeout}
	raw, err := dialer.DialContext(ctx, "tcp", seed.IMAPAddress)
	if err != nil {
		return nil, fmt.Errorf("%s: connect to %s: %w", seed.Name, seed.IMAPAddress, err)
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
	if d.TLSConfig != nil {
		tlsConfig = d.TLSConfig.Clone()
		if tlsConfig.ServerName == "" {
			tlsConfig.ServerName = host
		}
	}
	handshakeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	secured := tls.Client(raw, tlsConfig)
	if err := secured.HandshakeContext(handshakeCtx); err != nil {
		ignore(raw.Close()) // the handshake error is the one to report
		return nil, fmt.Errorf("%s: TLS handshake with %s: %w", seed.Name, seed.IMAPAddress, err)
	}
	client := imapclient.New(secured, nil)
	if err := client.WaitGreeting(); err != nil {
		ignore(client.Close()) // the greeting error is the one to report
		return nil, fmt.Errorf("%s: read the IMAP greeting: %w", seed.Name, err)
	}
	if err := client.Login(seed.Username, seed.Password).Wait(); err != nil {
		ignore(client.Close()) // the sign-in error is the one to report
		return nil, fmt.Errorf("%s: sign in failed: %s", seed.Name, imapReason(err))
	}
	stopWake := context.AfterFunc(ctx, func() { ignore(client.Close()) }) // closing wakes a read blocked at cancellation
	return &imapMailbox{client: client, stopWake: stopWake}, nil
}

// imapReason is the server's own explanation of a refusal, which names the
// reason (for example "invalid credentials") and not the credentials; other
// errors are reported as they are.
func imapReason(err error) string {
	var imapErr *imap.Error
	if errors.As(err, &imapErr) && imapErr.Text != "" {
		return imapErr.Text
	}
	return err.Error()
}

// imapMailbox is a seed mailbox over one IMAP connection.
type imapMailbox struct {
	client   *imapclient.Client
	stopWake func() bool
	// selected is the folder open for writing.
	selected string
}

var _ Mailbox = (*imapMailbox)(nil)

// Folders lists every folder with its SPECIAL-USE attributes.
func (m *imapMailbox) Folders(ctx context.Context) ([]Folder, error) {
	var options *imap.ListOptions
	if capabilities := m.client.Caps(); capabilities.Has(imap.CapSpecialUse) && capabilities.Has(imap.CapListExtended) {
		options = &imap.ListOptions{ReturnSpecialUse: true}
	}
	listed, err := m.client.List("", "*", options).Collect()
	if err != nil {
		return nil, fmt.Errorf("list folders: %w", wrapContext(ctx, err))
	}
	folders := make([]Folder, 0, len(listed))
	for _, entry := range listed {
		attributes := make([]string, 0, len(entry.Attrs))
		for _, attribute := range entry.Attrs {
			attributes = append(attributes, string(attribute))
		}
		folders = append(folders, Folder{Name: entry.Mailbox, Attributes: attributes})
	}
	return folders, nil
}

// selectFolder opens folder for reading and writing unless it is open.
func (m *imapMailbox) selectFolder(ctx context.Context, folder string) error {
	if m.selected == folder {
		return nil
	}
	if _, err := m.client.Select(folder, nil).Wait(); err != nil {
		m.selected = ""
		return fmt.Errorf("select %q: %w", folder, wrapContext(ctx, err))
	}
	m.selected = folder
	return nil
}

// Find searches folder for a subject containing tag and reads the header of
// the first hit.
func (m *imapMailbox) Find(ctx context.Context, folder, tag string) (*FoundMessage, error) {
	if err := m.selectFolder(ctx, folder); err != nil {
		return nil, err
	}
	criteria := &imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Subject", Value: tag}}}
	found, err := m.client.UIDSearch(criteria, nil).Wait()
	if err != nil {
		return nil, fmt.Errorf("search %q: %w", folder, wrapContext(ctx, err))
	}
	uids := found.AllUIDs()
	if len(uids) == 0 {
		return nil, ErrNotFound
	}
	section := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, Peek: true}
	options := &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}
	fetched, err := m.client.Fetch(imap.UIDSetNum(uids[0]), options).Collect()
	if err != nil {
		return nil, fmt.Errorf("fetch the header from %q: %w", folder, wrapContext(ctx, err))
	}
	for _, entry := range fetched {
		if entry.UID == uids[0] {
			return &FoundMessage{ID: uint32(entry.UID), Header: parseHeader(entry.FindBodySection(section))}, nil
		}
	}
	return nil, fmt.Errorf("the message vanished from %q", folder)
}

// parseHeader reads a header section. A section that stops early (a missing
// blank line) still yields the fields before it.
func parseHeader(section []byte) textproto.MIMEHeader {
	if !bytes.HasSuffix(section, []byte("\r\n\r\n")) {
		section = append(bytes.Clone(section), "\r\n\r\n"...)
	}
	header, err := textproto.NewReader(bufio.NewReader(bytes.NewReader(section))).ReadMIMEHeader()
	ignore(err) // a malformed line ends the header; the fields read so far are kept
	return header
}

// Delete flags the message deleted and expunges it. With UIDPLUS only that
// message is expunged.
func (m *imapMailbox) Delete(ctx context.Context, folder string, message *FoundMessage) error {
	if err := m.selectFolder(ctx, folder); err != nil {
		return err
	}
	uid := imap.UIDSetNum(imap.UID(message.ID))
	flags := &imap.StoreFlags{Op: imap.StoreFlagsAdd, Silent: true, Flags: []imap.Flag{imap.FlagDeleted}}
	if err := m.client.Store(uid, flags, nil).Close(); err != nil {
		return fmt.Errorf("flag the message deleted in %q: %w", folder, wrapContext(ctx, err))
	}
	expunge := m.client.Expunge()
	if m.client.Caps().Has(imap.CapUIDPlus) {
		expunge = m.client.UIDExpunge(uid)
	}
	if err := expunge.Close(); err != nil {
		return fmt.Errorf("expunge in %q: %w", folder, wrapContext(ctx, err))
	}
	return nil
}

// Close signs out and closes the connection.
func (m *imapMailbox) Close() error {
	m.stopWake()
	logoutErr := m.client.Logout().Wait()
	closeErr := m.client.Close()
	return errors.Join(logoutErr, closeErr)
}

// wrapContext reports the context's error when the call failed because the
// connection was closed at cancellation.
func wrapContext(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("canceled: %w", ctx.Err())
	}
	return err
}
