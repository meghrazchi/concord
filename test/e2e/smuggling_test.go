//go:build e2e

package e2e

import (
	"errors"
	"net/smtp"
	"net/textproto"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Replies of internal/smtpd to a bare CR or LF in the message (errBareLineEnd).
const (
	bareLineEndCode           = 550
	bareLineEndEnhancedStatus = "5.6.0"
)

// smugglingVectors are the end-of-data spellings an outbound server that
// accepts bare line endings would read as the end of the message, and a
// second server that does not would read as message data (SMTP smuggling,
// CVE-2023-51764). Each has a second transaction behind it.
var smugglingVectors = []struct {
	name      string
	endOfData string
}{
	{"LF dot LF", "\n.\n"},
	{"CRLF dot LF", "\r\n.\n"},
	{"LF dot CRLF", "\n.\r\n"},
}

// sendRawData sends payload as the DATA of an open transaction, byte for
// byte (net/smtp's own writer would repair bare line endings), then ends it
// with CRLF dot CRLF and returns the server's reply.
func sendRawData(t *testing.T, client *smtp.Client, payload string) (code int, message string) {
	t.Helper()
	require.NoError(t, client.Text.PrintfLine("DATA"))
	_, _, err := client.Text.ReadResponse(354)
	require.NoError(t, err)
	_, err = client.Text.W.WriteString(payload + "\r\n.\r\n")
	require.NoError(t, err)
	require.NoError(t, client.Text.W.Flush())

	code, message, err = client.Text.ReadResponse(250)
	var protocolError *textproto.Error
	if errors.As(err, &protocolError) {
		return protocolError.Code, protocolError.Msg
	}
	require.NoError(t, err)
	return code, message
}

// TestSMTPSmugglingIsRejected proves that submission refuses a message whose
// body hides a second SMTP transaction behind a bare-line-ending end of data:
// the server answers 550 5.6.0, nothing of either part reaches Mailpit, and
// the connection still carries a well-formed message afterwards.
//
//nolint:paralleltest,tparallel // one shared stack; the mailbox checks follow the sends
func TestSMTPSmugglingIsRejected(t *testing.T) {
	stack := load(t)
	from := "smuggle@" + stack.domain
	smuggleMarker := "e2e-smuggle-" + stack.run
	cleanSubject := "e2e smuggling clean follow-up " + stack.run

	client := dialSubmission(t, stack, "smuggling")
	for _, vector := range smugglingVectors {
		t.Run(vector.name, func(t *testing.T) {
			require.NoError(t, client.Mail(from))
			require.NoError(t, client.Rcpt("first@example.org"))
			payload := "From: " + from + "\r\nTo: first@example.org\r\nSubject: " + smuggleMarker + " first\r\n\r\nhello" +
				vector.endOfData +
				"MAIL FROM:<smuggled@" + stack.domain + ">\r\n" +
				"RCPT TO:<second@example.org>\r\n" +
				"DATA\r\n" +
				"From: smuggled@" + stack.domain + "\r\nTo: second@example.org\r\nSubject: " + smuggleMarker + " smuggled\r\n\r\nsmuggled body"

			code, message := sendRawData(t, client, payload)

			assert.Equal(t, bareLineEndCode, code, "%s", message)
			assert.True(t, strings.HasPrefix(message, bareLineEndEnhancedStatus), "reply %q", message)
		})
	}

	// The rejection leaves the session open and the transaction reset: the
	// next well-formed message on the same connection is accepted.
	require.NoError(t, client.Mail(from))
	require.NoError(t, client.Rcpt("clean@example.org"))
	writer, err := client.Data()
	require.NoError(t, err)
	_, err = writer.Write([]byte(plainMessage(stack, from, "clean@example.org", cleanSubject, "e2e-smuggling-clean-"+stack.run, "clean")))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	require.NoError(t, client.Quit())

	// The clean message is the clock: once it has been through the pipeline,
	// anything smuggled behind it would have been too.
	waitForMailpitMessage(t, stack, cleanSubject)
	assert.Empty(t, searchMailpit(t, stack, `subject:"`+smuggleMarker+`"`), "no part of a smuggled message may be delivered")
}
