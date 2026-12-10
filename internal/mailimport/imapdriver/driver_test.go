package imapdriver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/mailimport"
	"github.com/meghrazchi/concord/internal/mailimport/imaptest"
	"github.com/meghrazchi/concord/internal/platform/testnet"
)

const (
	testUser     = "ana@example.org"
	testPassword = "correct-horse-battery-staple"
)

func startPlain(t *testing.T, folders ...string) (*Client, *imaptest.Server) {
	t.Helper()
	server := imaptest.Start(t, imaptest.Options{Username: testUser, Password: testPassword, Folders: folders})
	client := New(Config{Address: server.Address, Username: testUser, Password: testPassword, AllowPlaintext: true})
	t.Cleanup(func() { _ = client.Close() })
	return client, server
}

func message(messageID, text string) []byte {
	return []byte(fmt.Sprintf("From: ana@example.org\r\nSubject: hi\r\nMessage-ID: <%s>\r\n\r\n%s", messageID, text))
}

func TestAppendThenReadBack(t *testing.T) {
	t.Parallel()
	client, _ := startPlain(t)
	received := time.Date(2024, 2, 29, 13, 45, 10, 0, time.UTC)
	body := message("one@example.org", "hello world")

	require.NoError(t, client.Append(t.Context(), "INBOX", mailimport.AppendMessage{
		Flags: []string{`\Seen`, `\Flagged`}, InternalDate: received, Body: body,
	}))

	state, err := client.Select(t.Context(), "INBOX")
	require.NoError(t, err)
	assert.Equal(t, uint32(1), state.Messages)
	assert.NotZero(t, state.UIDValidity)

	metas, err := client.ListMessages(t.Context(), "INBOX", 0)
	require.NoError(t, err)
	require.Len(t, metas, 1)
	assert.Equal(t, "one@example.org", metas[0].MessageID, "the Message-ID comes without angle brackets")
	assert.ElementsMatch(t, []string{`\Seen`, `\Flagged`}, metas[0].Flags, "flags are kept")
	assert.True(t, metas[0].InternalDate.Equal(received), "INTERNALDATE is kept: %s", metas[0].InternalDate)
	assert.Equal(t, int64(len(body)), metas[0].Size)

	fetched, err := client.Fetch(t.Context(), "INBOX", metas[0].UID)
	require.NoError(t, err)
	assert.Equal(t, body, fetched)
}

func TestListMessagesAfterUID(t *testing.T) {
	t.Parallel()
	client, _ := startPlain(t)
	for _, id := range []string{"a", "b", "c"} {
		require.NoError(t, client.Append(t.Context(), "INBOX", mailimport.AppendMessage{Body: message(id, "x")}))
	}

	after1, err := client.ListMessages(t.Context(), "INBOX", 1)
	require.NoError(t, err)
	require.Len(t, after1, 2)
	assert.Equal(t, []uint32{2, 3}, []uint32{after1[0].UID, after1[1].UID})

	afterLast, err := client.ListMessages(t.Context(), "INBOX", 3)
	require.NoError(t, err)
	assert.Empty(t, afterLast, "a server answers N:* with the last message; it is filtered out")
}

func TestListMessagesOfAnEmptyFolder(t *testing.T) {
	t.Parallel()
	client, _ := startPlain(t)
	metas, err := client.ListMessages(t.Context(), "INBOX", 0)
	require.NoError(t, err)
	assert.Empty(t, metas)
}

func TestFetchDoesNotMarkTheMessageRead(t *testing.T) {
	t.Parallel()
	client, _ := startPlain(t)
	require.NoError(t, client.Append(t.Context(), "INBOX", mailimport.AppendMessage{Body: message("a", "x")}))
	_, err := client.Fetch(t.Context(), "INBOX", 1)
	require.NoError(t, err)
	metas, err := client.ListMessages(t.Context(), "INBOX", 0)
	require.NoError(t, err)
	assert.NotContains(t, metas[0].Flags, `\Seen`)
}

func TestFetchOfAMissingMessage(t *testing.T) {
	t.Parallel()
	client, _ := startPlain(t)
	_, err := client.Fetch(t.Context(), "INBOX", 99)
	require.ErrorContains(t, err, "no longer on the server")
	var transient *mailimport.TransientError
	assert.NotErrorAs(t, err, &transient)
}

func TestListFolders(t *testing.T) {
	t.Parallel()
	client, _ := startPlain(t, "Sent", "Clients/Acme")
	folders, err := client.ListFolders(t.Context())
	require.NoError(t, err)
	names := make([]string, 0, len(folders))
	for _, folder := range folders {
		names = append(names, folder.Name)
		assert.Equal(t, '/', folder.Delimiter)
	}
	assert.ElementsMatch(t, []string{"INBOX", "Sent", "Clients/Acme"}, names)
}

func TestCreateFolderIsIdempotent(t *testing.T) {
	t.Parallel()
	client, _ := startPlain(t)
	require.NoError(t, client.CreateFolder(t.Context(), "Archive"))
	require.NoError(t, client.CreateFolder(t.Context(), "Archive"), "an existing folder is not an error")
	folders, err := client.ListFolders(t.Context())
	require.NoError(t, err)
	assert.Len(t, folders, 2)
}

func TestHasMessageID(t *testing.T) {
	t.Parallel()
	client, _ := startPlain(t)
	require.NoError(t, client.Append(t.Context(), "INBOX", mailimport.AppendMessage{Body: message("known@example.org", "x")}))

	found, err := client.HasMessageID(t.Context(), "INBOX", "known@example.org")
	require.NoError(t, err)
	assert.True(t, found)
	found, err = client.HasMessageID(t.Context(), "INBOX", "unknown@example.org")
	require.NoError(t, err)
	assert.False(t, found)
	found, err = client.HasMessageID(t.Context(), "INBOX", "own@example.org")
	require.NoError(t, err)
	assert.False(t, found, "a longer ID that contains the text does not match")
}

func TestAppendToAMissingFolderFails(t *testing.T) {
	t.Parallel()
	client, _ := startPlain(t)
	err := client.Append(t.Context(), "Nowhere", mailimport.AppendMessage{Body: message("a", "x")})
	require.Error(t, err)
	var transient *mailimport.TransientError
	assert.NotErrorAs(t, err, &transient, "a refused APPEND is final for that message")
}

func TestSelectOfAMissingFolder(t *testing.T) {
	t.Parallel()
	client, _ := startPlain(t)
	_, err := client.Select(t.Context(), "Nowhere")
	require.Error(t, err)
}

func TestWrongPasswordFailsWithoutRetryOrLeak(t *testing.T) {
	t.Parallel()
	server := imaptest.Start(t, imaptest.Options{Username: testUser, Password: testPassword})
	const wrong = "wrong-secret-0123"
	client := New(Config{Address: server.Address, Username: testUser, Password: wrong, AllowPlaintext: true})

	_, err := client.ListFolders(t.Context())

	require.Error(t, err)
	var transient *mailimport.TransientError
	assert.NotErrorAs(t, err, &transient, "a bad password is not worth retrying")
	assert.NotContains(t, err.Error(), wrong)
	assert.NotContains(t, err.Error(), testPassword)
}

func TestUnknownUserFails(t *testing.T) {
	t.Parallel()
	server := imaptest.Start(t, imaptest.Options{Username: testUser, Password: testPassword})
	client := New(Config{Address: server.Address, Username: "nobody@example.org", Password: testPassword, AllowPlaintext: true})
	_, err := client.ListFolders(t.Context())
	require.Error(t, err)
}

func TestTLSConnectionWithATrustedCertificate(t *testing.T) {
	t.Parallel()
	server := imaptest.Start(t, imaptest.Options{Username: testUser, Password: testPassword, TLS: true})
	client := New(Config{Address: server.Address, Username: testUser, Password: testPassword, TLSConfig: server.ClientTLS})
	t.Cleanup(func() { _ = client.Close() })

	folders, err := client.ListFolders(t.Context())

	require.NoError(t, err)
	assert.Len(t, folders, 1)
}

func TestTLSRejectsAnUntrustedCertificate(t *testing.T) {
	t.Parallel()
	server := imaptest.Start(t, imaptest.Options{Username: testUser, Password: testPassword, TLS: true})
	client := New(Config{Address: server.Address, Username: testUser, Password: testPassword}) // system roots

	_, err := client.ListFolders(t.Context())

	require.ErrorContains(t, err, "TLS handshake")
}

func TestPlaintextIsNotUsedUnlessAllowed(t *testing.T) {
	t.Parallel()
	server := imaptest.Start(t, imaptest.Options{Username: testUser, Password: testPassword}) // plaintext server
	client := New(Config{Address: server.Address, Username: testUser, Password: testPassword})

	_, err := client.ListFolders(t.Context())

	require.Error(t, err, "a TLS client does not fall back to plaintext")
	assert.NotContains(t, err.Error(), testPassword)
}

func TestInvalidAddress(t *testing.T) {
	t.Parallel()
	client := New(Config{Address: "no-port", Username: testUser, Password: testPassword})
	_, err := client.ListFolders(t.Context())
	require.Error(t, err)
}

func TestDeadServerIsTransient(t *testing.T) {
	t.Parallel()
	for name, address := range map[string]string{
		"reset":       testnet.DeadAddr(t),
		"unreachable": testnet.UnreachableAddr,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := New(Config{Address: address, Username: testUser, Password: testPassword, AllowPlaintext: true, DialTimeout: time.Second})
			_, err := client.ListFolders(t.Context())
			var transient *mailimport.TransientError
			require.ErrorAs(t, err, &transient, "a connection that cannot be made is retried with backoff")
		})
	}
}

func TestCancelledContextStopsTheCall(t *testing.T) {
	t.Parallel()
	client, _ := startPlain(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := client.ListFolders(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

func TestReconnectsAfterTheConnectionDrops(t *testing.T) {
	t.Parallel()
	client, _ := startPlain(t)
	require.NoError(t, client.Append(t.Context(), "INBOX", mailimport.AppendMessage{Body: message("a", "x")}))
	_, err := client.ListMessages(t.Context(), "INBOX", 0)
	require.NoError(t, err)

	client.drop() // as after a BYE

	metas, err := client.ListMessages(t.Context(), "INBOX", 0)
	require.NoError(t, err, "the next call signs in again and reselects the folder")
	assert.Len(t, metas, 1)
}

func TestRenumberedFolderAfterReconnectIsRefused(t *testing.T) {
	t.Parallel()
	client, server := startPlain(t)
	_, err := client.ListMessages(t.Context(), "INBOX", 0)
	require.NoError(t, err)

	// The folder is deleted and created again: new UIDVALIDITY.
	require.NoError(t, server.User.Delete("INBOX"))
	require.NoError(t, server.User.Create("INBOX", nil))
	client.drop()

	_, err = client.ListMessages(t.Context(), "INBOX", 0)
	require.ErrorIs(t, err, errUIDValidityChanged)
}

func TestCloseWithoutConnection(t *testing.T) {
	t.Parallel()
	require.NoError(t, New(Config{}).Close())
}

func TestClassify(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want errorKind
	}{
		{"throttled code", &imap.Error{Type: imap.StatusResponseTypeNo, Code: "THROTTLED", Text: "slow down"}, errorKind{transient: true, throttled: true}},
		{"unavailable code", &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeUnavailable, Text: "try later"}, errorKind{transient: true, throttled: true}},
		{"gmail bandwidth", &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeAlert, Text: "Account exceeded command or bandwidth limits."}, errorKind{transient: true, throttled: true}},
		{"gmail connections", &imap.Error{Type: imap.StatusResponseTypeNo, Text: "Too many simultaneous connections."}, errorKind{transient: true, throttled: true}},
		{"microsoft throttled", &imap.Error{Type: imap.StatusResponseTypeNo, Text: "Request is throttled. Suggested Backoff Time: 20000 milliseconds"}, errorKind{transient: true, throttled: true}},
		{"microsoft unavailable", &imap.Error{Type: imap.StatusResponseTypeNo, Text: "Server Unavailable. 15"}, errorKind{transient: true, throttled: true}},
		{"bye", &imap.Error{Type: imap.StatusResponseTypeBye, Text: "Connection is closed. 13"}, errorKind{transient: true, throttled: true, dropConnection: true}},
		{"wrapped throttle", fmt.Errorf("fetch: %w", &imap.Error{Type: imap.StatusResponseTypeNo, Text: "Rate limit exceeded"}), errorKind{transient: true, throttled: true}},
		{"connection lost", io.ErrUnexpectedEOF, errorKind{transient: true, dropConnection: true}},
		{"wrapped eof", fmt.Errorf("read: %w", io.EOF), errorKind{transient: true, dropConnection: true}},
		{"bad credentials", &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeAuthenticationFailed, Text: "Invalid credentials"}, errorKind{}},
		{"no such mailbox", &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeNonExistent, Text: "no such mailbox"}, errorKind{}},
		{"over quota", &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeOverQuota, Text: "mailbox full"}, errorKind{}},
		{"bad command", &imap.Error{Type: imap.StatusResponseTypeBad, Text: "syntax"}, errorKind{}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, test.want, classify(test.err))
		})
	}
}

func TestFailWrapsTransientErrors(t *testing.T) {
	t.Parallel()
	client := New(Config{})
	require.NoError(t, client.fail(t.Context(), nil))

	err := client.fail(t.Context(), &imap.Error{Type: imap.StatusResponseTypeNo, Text: "throttled"})
	var transient *mailimport.TransientError
	require.ErrorAs(t, err, &transient)
	assert.True(t, transient.Throttled)

	permanent := &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeNonExistent}
	require.ErrorIs(t, client.fail(t.Context(), permanent), permanent)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, client.fail(canceled, errors.New("read: use of closed connection")), context.Canceled)
}
