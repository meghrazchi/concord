package searchindex

import (
	"crypto/sha256"
	"encoding/hex"
	"net/mail"
	"path"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/inbox/mimeparse"
	"github.com/meghrazchi/concord/internal/search"
)

// DefaultFolder is where a delivered message is indexed: the hook runs
// before the mail server files the message, so new mail is in the inbox.
const DefaultFolder = "inbox"

// maxListedRecipients bounds the To and Cc addresses read from headers;
// search.NormalizeDocument keeps at most search.MaxRecipients of them.
const maxListedRecipients = search.MaxRecipients

// MessageID is the ID a message is indexed under inside its mailbox: a
// digest of the raw message, so a retried hook call indexes the same
// document again instead of adding one.
func MessageID(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "h" + hex.EncodeToString(sum[:16])
}

// NewDocument builds the document of a message delivered to a mailbox: the
// sender, the To and Cc recipients, the subject, the plain text of the body
// (search.NormalizeDocument keeps the first 64 KiB), the extensions of the
// attachments, the size and the receive time. It is unread, in the inbox.
// The body of an HTML-only message is not indexed.
func NewDocument(ref search.Ref, msg *mimeparse.Message, sizeBytes int64, receivedAt time.Time) search.Document {
	document := search.Document{
		Ref: ref, Folder: DefaultFolder, From: parseFrom(msg.Header("From")),
		Subject: msg.Header("Subject"), Text: msg.Text, Unread: true,
		SizeBytes: sizeBytes, ReceivedAt: receivedAt,
	}
	for _, header := range []string{"To", "Cc"} {
		document.To = append(document.To, parseAddresses(msg.Header(header))...)
	}
	for _, attachment := range msg.Attachments {
		if extension := strings.TrimPrefix(strings.ToLower(path.Ext(attachment.Filename)), "."); extension != "" {
			document.AttachmentTypes = append(document.AttachmentTypes, extension)
		}
	}
	document.HasAttachment = len(msg.Attachments) > 0
	return document
}

func parseFrom(header string) search.Address {
	parsed, err := mail.ParseAddress(header)
	if err != nil {
		return search.Address{}
	}
	return search.Address{Name: parsed.Name, Address: parsed.Address}
}

func parseAddresses(header string) []search.Address {
	list, err := mail.ParseAddressList(header)
	if err != nil {
		return nil
	}
	out := make([]search.Address, 0, min(len(list), maxListedRecipients))
	for _, parsed := range list {
		if len(out) == maxListedRecipients {
			break
		}
		out = append(out, search.Address{Name: parsed.Name, Address: parsed.Address})
	}
	return out
}
