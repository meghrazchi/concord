// Package imapdriver implements the mailimport Source and Destination ports
// over IMAP with github.com/emersion/go-imap/v2.
//
// A Client connects on first use (implicit TLS, then LOGIN) and reconnects
// after a lost connection, so the importer only has to retry the
// operations that fail with a mailimport.TransientError. The password is
// held in memory only; no error or log line carries it.
package imapdriver

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/meghrazchi/concord/internal/mailimport"
)

// defaultDialTimeout bounds the TCP connect and TLS handshake.
const defaultDialTimeout = 30 * time.Second

// Config is how to reach and sign in to one IMAP account.
type Config struct {
	// Address is host:port, for example imap.gmail.com:993.
	Address  string
	Username string
	// Password is the account or app password. It is never printed.
	Password string
	// AllowPlaintext connects without TLS. Only the command line's
	// --insecure-dev flag sets it, and only for localhost.
	AllowPlaintext bool
	// TLSConfig overrides the default TLS settings (tests trust a private
	// CA). Nil means TLS 1.2 or later and certificate verification against
	// the system roots.
	TLSConfig   *tls.Config
	DialTimeout time.Duration
}

// Client is one IMAP session. It implements mailimport.Source and
// mailimport.Destination and is used by one goroutine.
type Client struct {
	config   Config
	conn     *imapclient.Client
	stopWake func() bool
	// selected is the folder open on the current connection.
	selected string
	// validity is the UIDVALIDITY seen for each folder in this process, to
	// notice a renumbering across a reconnect.
	validity map[string]uint32
}

var (
	_ mailimport.Source      = (*Client)(nil)
	_ mailimport.Destination = (*Client)(nil)
)

// New returns a Client that connects on first use.
func New(config Config) *Client {
	return &Client{config: config, validity: make(map[string]uint32)}
}

// connect opens the connection and signs in, unless one is open.
func (c *Client) connect(ctx context.Context) error {
	if c.conn != nil {
		return nil
	}
	timeout := c.config.DialTimeout
	if timeout <= 0 {
		timeout = defaultDialTimeout
	}
	dialer := net.Dialer{Timeout: timeout}
	raw, err := dialer.DialContext(ctx, "tcp", c.config.Address)
	if err != nil {
		return fmt.Errorf("connect to %s: %w", c.config.Address, err)
	}
	netConn := raw
	if !c.config.AllowPlaintext {
		secured, err := c.handshake(ctx, raw, timeout)
		if err != nil {
			_ = raw.Close() //nolint:gosec // the handshake error is the one to report
			return err
		}
		netConn = secured
	}
	client := imapclient.New(netConn, nil)
	if err := client.WaitGreeting(); err != nil {
		_ = client.Close() //nolint:gosec // the greeting error is the one to report
		return fmt.Errorf("read greeting from %s: %w", c.config.Address, err)
	}
	if err := client.Login(c.config.Username, c.config.Password).Wait(); err != nil {
		_ = client.Close() //nolint:gosec // the login error is the one to report
		return fmt.Errorf("sign in to %s: %w", c.config.Address, err)
	}
	c.conn = client
	c.stopWake = context.AfterFunc(ctx, func() { _ = client.Close() }) //nolint:gosec // closing wakes a blocked read after cancellation
	return nil
}

func (c *Client) handshake(ctx context.Context, raw net.Conn, timeout time.Duration) (net.Conn, error) {
	host, _, err := net.SplitHostPort(c.config.Address)
	if err != nil {
		return nil, fmt.Errorf("address %q: %w", c.config.Address, err)
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
	if c.config.TLSConfig != nil {
		tlsConfig = c.config.TLSConfig.Clone()
		if tlsConfig.ServerName == "" {
			tlsConfig.ServerName = host
		}
	}
	handshakeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	secured := tls.Client(raw, tlsConfig)
	if err := secured.HandshakeContext(handshakeCtx); err != nil {
		return nil, fmt.Errorf("TLS handshake with %s: %w", c.config.Address, err)
	}
	return secured, nil
}

// drop forgets the connection after it broke or the server said BYE.
func (c *Client) drop() {
	if c.conn == nil {
		return
	}
	if c.stopWake != nil {
		c.stopWake()
		c.stopWake = nil
	}
	_ = c.conn.Close() //nolint:gosec // the connection is already unusable
	c.conn = nil
	c.selected = ""
}

// Close signs out and closes the connection.
func (c *Client) Close() error {
	if c.conn == nil {
		return nil
	}
	ignore(c.conn.Logout().Wait()) // a failed LOGOUT changes nothing: the connection is closed next
	c.drop()
	return nil
}

// fail turns an error of the go-imap client into the importer's vocabulary:
// a TransientError for throttling and lost connections, the error itself
// otherwise. A BYE or a lost connection also drops the connection so the
// next call reconnects.
func (c *Client) fail(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("import interrupted: %w", ctx.Err())
	}
	kind := classify(err)
	if kind.dropConnection {
		c.drop()
	}
	if kind.transient {
		return &mailimport.TransientError{Err: err, Throttled: kind.throttled}
	}
	return err
}

// errorKind is how the importer should treat an IMAP error.
type errorKind struct {
	transient      bool
	throttled      bool
	dropConnection bool
}

// throttleWords mark a NO whose text says the server is limiting us: Gmail
// ("Account exceeded command or bandwidth limits", "Too many simultaneous
// connections"), Microsoft 365 ("Request is throttled", "Server Unavailable").
var throttleWords = []string{"throttl", "bandwidth", "too many", "rate limit", "try again", "temporar", "unavailable"}

// throttleCodes are response codes that ask the client to come back later.
var throttleCodes = []imap.ResponseCode{"THROTTLED", imap.ResponseCodeUnavailable, imap.ResponseCodeInUse}

// classify decides whether err is worth retrying. A BYE and any error that
// is not an IMAP status response (the connection broke) are transient and
// drop the connection; a NO or BAD is transient only when it says the server
// is throttling.
func classify(err error) errorKind {
	var imapErr *imap.Error
	if !errors.As(err, &imapErr) {
		return errorKind{transient: true, dropConnection: true}
	}
	if imapErr.Type == imap.StatusResponseTypeBye {
		return errorKind{transient: true, throttled: true, dropConnection: true}
	}
	if slices.Contains(throttleCodes, imapErr.Code) {
		return errorKind{transient: true, throttled: true}
	}
	text := strings.ToLower(imapErr.Text)
	for _, word := range throttleWords {
		if strings.Contains(text, word) {
			return errorKind{transient: true, throttled: true}
		}
	}
	return errorKind{}
}

// ListFolders lists every folder with its SPECIAL-USE attributes.
func (c *Client) ListFolders(ctx context.Context) ([]mailimport.FolderInfo, error) {
	if err := c.connect(ctx); err != nil {
		return nil, c.fail(ctx, err)
	}
	var options *imap.ListOptions
	if caps := c.conn.Caps(); caps.Has(imap.CapSpecialUse) && caps.Has(imap.CapListExtended) {
		options = &imap.ListOptions{ReturnSpecialUse: true}
	}
	listed, err := c.conn.List("", "*", options).Collect()
	if err != nil {
		return nil, c.fail(ctx, fmt.Errorf("list folders: %w", err))
	}
	folders := make([]mailimport.FolderInfo, 0, len(listed))
	for _, entry := range listed {
		attributes := make([]string, 0, len(entry.Attrs))
		for _, attribute := range entry.Attrs {
			attributes = append(attributes, string(attribute))
		}
		folders = append(folders, mailimport.FolderInfo{Name: entry.Mailbox, Delimiter: entry.Delim, Attributes: attributes})
	}
	return folders, nil
}

// Select opens folder read-only and records its UIDVALIDITY.
func (c *Client) Select(ctx context.Context, folder string) (mailimport.FolderState, error) {
	if err := c.connect(ctx); err != nil {
		return mailimport.FolderState{}, c.fail(ctx, err)
	}
	data, err := c.conn.Select(folder, &imap.SelectOptions{ReadOnly: true}).Wait()
	if err != nil {
		return mailimport.FolderState{}, c.fail(ctx, fmt.Errorf("select %q: %w", folder, err))
	}
	c.selected = folder
	c.validity[folder] = data.UIDValidity
	return mailimport.FolderState{UIDValidity: data.UIDValidity, Messages: data.NumMessages}, nil
}

// errUIDValidityChanged is final: the folder was renumbered between two
// connections of one run, so remembered UIDs no longer mean the same messages.
var errUIDValidityChanged = errors.New("the folder was renumbered during the import (UIDVALIDITY changed); run the import again")

// ensureSelected opens folder unless it is open already, and fails if a
// reconnect finds it renumbered.
func (c *Client) ensureSelected(ctx context.Context, folder string) error {
	if c.conn != nil && c.selected == folder {
		return nil
	}
	previous, known := c.validity[folder]
	state, err := c.Select(ctx, folder)
	if err != nil {
		return err
	}
	if known && previous != state.UIDValidity {
		return errUIDValidityChanged
	}
	return nil
}

// ListMessages returns metadata of the messages with a UID above afterUID.
func (c *Client) ListMessages(ctx context.Context, folder string, afterUID uint32) ([]mailimport.MessageMeta, error) {
	if err := c.ensureSelected(ctx, folder); err != nil {
		return nil, err
	}
	// Stop 0 means "*". A server answers "N:*" with the last message even
	// when N is past the end, so the UIDs are filtered again below.
	uids := imap.UIDSet{imap.UIDRange{Start: imap.UID(afterUID) + 1}}
	options := &imap.FetchOptions{UID: true, Flags: true, InternalDate: true, RFC822Size: true, Envelope: true}
	fetched, err := c.conn.Fetch(uids, options).Collect()
	if err != nil {
		return nil, c.fail(ctx, fmt.Errorf("list messages of %q: %w", folder, err))
	}
	messages := make([]mailimport.MessageMeta, 0, len(fetched))
	for _, entry := range fetched {
		if uint32(entry.UID) <= afterUID {
			continue
		}
		messages = append(messages, messageMeta(entry))
	}
	slices.SortFunc(messages, func(first, second mailimport.MessageMeta) int {
		return cmp.Compare(first.UID, second.UID)
	})
	return messages, nil
}

func messageMeta(entry *imapclient.FetchMessageBuffer) mailimport.MessageMeta {
	meta := mailimport.MessageMeta{
		UID:          uint32(entry.UID),
		Size:         entry.RFC822Size,
		InternalDate: entry.InternalDate,
	}
	for _, flag := range entry.Flags {
		meta.Flags = append(meta.Flags, string(flag))
	}
	if entry.Envelope != nil {
		meta.MessageID = strings.TrimSpace(entry.Envelope.MessageID)
	}
	return meta
}

// Fetch returns the raw message, leaving it unread on the source.
func (c *Client) Fetch(ctx context.Context, folder string, uid uint32) ([]byte, error) {
	if err := c.ensureSelected(ctx, folder); err != nil {
		return nil, err
	}
	section := &imap.FetchItemBodySection{Peek: true}
	options := &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}
	fetched, err := c.conn.Fetch(imap.UIDSetNum(imap.UID(uid)), options).Collect()
	if err != nil {
		return nil, c.fail(ctx, fmt.Errorf("fetch UID %d of %q: %w", uid, folder, err))
	}
	for _, entry := range fetched {
		if uint32(entry.UID) == uid {
			return entry.FindBodySection(section), nil
		}
	}
	return nil, fmt.Errorf("UID %d of %q is no longer on the server", uid, folder)
}

// CreateFolder creates folder; one that exists already is fine.
func (c *Client) CreateFolder(ctx context.Context, folder string) error {
	if err := c.connect(ctx); err != nil {
		return c.fail(ctx, err)
	}
	err := c.conn.Create(folder, nil).Wait()
	var imapErr *imap.Error
	if errors.As(err, &imapErr) && imapErr.Code == imap.ResponseCodeAlreadyExists {
		return nil
	}
	if err != nil {
		return c.fail(ctx, fmt.Errorf("create folder %q: %w", folder, err))
	}
	return nil
}

// HasMessageID looks for a Message-ID header in folder.
func (c *Client) HasMessageID(ctx context.Context, folder, messageID string) (bool, error) {
	if err := c.ensureSelected(ctx, folder); err != nil {
		return false, err
	}
	criteria := &imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{
		{Key: "Message-ID", Value: "<" + messageID + ">"},
	}}
	found, err := c.conn.UIDSearch(criteria, nil).Wait()
	if err != nil {
		return false, c.fail(ctx, fmt.Errorf("search %q: %w", folder, err))
	}
	return len(found.AllUIDs()) > 0, nil
}

// Append stores a message with its flags and internal date.
func (c *Client) Append(ctx context.Context, folder string, message mailimport.AppendMessage) error {
	if err := c.connect(ctx); err != nil {
		return c.fail(ctx, err)
	}
	options := &imap.AppendOptions{Time: message.InternalDate}
	for _, flag := range message.Flags {
		options.Flags = append(options.Flags, imap.Flag(flag))
	}
	command := c.conn.Append(folder, int64(len(message.Body)), options)
	if _, err := command.Write(message.Body); err != nil {
		_ = command.Close() //nolint:gosec // the write error is the one to report
		return c.fail(ctx, fmt.Errorf("append to %q: %w", folder, err))
	}
	if err := command.Close(); err != nil {
		return c.fail(ctx, fmt.Errorf("append to %q: %w", folder, err))
	}
	if _, err := command.Wait(); err != nil {
		return c.fail(ctx, fmt.Errorf("append to %q: %w", folder, err))
	}
	return nil
}

// ignore drops an error that nothing can be done about; the call site says
// why.
func ignore(error) {}
