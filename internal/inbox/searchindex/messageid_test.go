package searchindex_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox/searchindex"
	"github.com/meghrazchi/concord/internal/search"
)

func TestNormalizeMessageID(t *testing.T) {
	t.Parallel()
	valid := map[string]string{
		"<abc@Example.COM>":            "<abc@example.com>",
		"  <Abc.DEF+tag@host.test>  ":  "<Abc.DEF+tag@host.test>",
		"<a@b>":                        "<a@b>",
		"<weird@local@Host.Test>":      "<weird@local@host.test>",
		"<20261201.1@mail.example.nl>": "<20261201.1@mail.example.nl>",
		// Invalid UTF-8 in the domain is kept byte for byte, never expanded
		// to U+FFFD, so the result stays within the length limit.
		"<x@\xe1Y>": "<x@\xe1y>",
	}
	for in, want := range valid {
		got, ok := searchindex.NormalizeMessageID(in)
		require.True(t, ok, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{
		"", "   ", "abc@example.com", "<abc@example.com", "abc@example.com>", "<>", "<@example.com>", "<abc@>", "<abc>",
		"<a b@example.com>", "<a@exa mple.com>", "<a<b@example.com>", "<a@b>c>", "<a@b>\x00", "<" + strings.Repeat("a", 1000) + "@b>",
	} {
		_, ok := searchindex.NormalizeMessageID(in)
		assert.False(t, ok, "%q", in)
	}
}

func FuzzNormalizeMessageID(f *testing.F) {
	// The last seed is the input the nightly fuzzer found: invalid UTF-8
	// that strings.ToLower expanded past the 998-byte limit.
	for _, seed := range []string{
		"<a@b>", "<A@B.C>", " <x@y> ", "", "<", "<@>", "<a@b@c>", "<a b@c>",
		" <x@" + strings.Repeat("\xe1", 600) + "y> ",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, in string) {
		once, ok := searchindex.NormalizeMessageID(in)
		if !ok {
			return
		}
		twice, ok := searchindex.NormalizeMessageID(once)
		if !ok || twice != once {
			t.Fatalf("not idempotent: %q -> %q -> %q (%v)", in, once, twice, ok)
		}
	})
}

func FuzzMessageID(f *testing.F) {
	f.Add([]byte("Message-ID: <a@b>\r\nSubject: x\r\n\r\nbody"))
	f.Add([]byte("Subject: x\n\nbody"))
	f.Add([]byte(""))
	f.Fuzz(func(t *testing.T, raw []byte) {
		id := searchindex.MessageID(raw)
		if !search.ValidID(id) {
			t.Fatalf("not a valid document reference: %q", id)
		}
		if searchindex.MessageID(raw) != id {
			t.Fatal("not deterministic")
		}
	})
}

const body = "\r\n\r\nHello there\r\n"

func TestMessageIDUsesTheMessageIDHeader(t *testing.T) {
	t.Parallel()
	first := searchindex.MessageID([]byte("Message-ID: <abc@Example.com>\r\nSubject: one" + body))
	assert.True(t, search.ValidID(first))
	assert.True(t, strings.HasPrefix(first, "m"))

	assert.Equal(t, first, searchindex.MessageID([]byte("message-id:   <abc@EXAMPLE.COM>\nSubject: two\n\nAnother body\n")),
		"only the Message-ID matters when there is one, in any case of the name and of the domain")
	assert.NotEqual(t, first, searchindex.MessageID([]byte("Message-ID: <ABC@example.com>"+body)), "the local part is case-sensitive")
	assert.NotEqual(t, first, searchindex.MessageID([]byte("Message-ID: <abd@example.com>"+body)))
	assert.Equal(t, first, searchindex.MessageID([]byte("Message-ID:\r\n <abc@example.com>\r\nSubject: folded"+body)), "a folded header")
}

func TestMessageIDFallsBackToAStableDigestWithoutAUsableMessageID(t *testing.T) {
	t.Parallel()
	plain := []byte("From: a@b.test\r\nSubject: hello" + body)
	id := searchindex.MessageID(plain)
	assert.True(t, strings.HasPrefix(id, "h"))
	assert.True(t, search.ValidID(id))

	delivered := []byte("Received: from mx.example by stalwart\r\nReturn-Path: <a@b.test>\r\nDelivered-To: x@y.test\r\n" +
		"X-Original-To: x@y.test\r\nAuthentication-Results: mx; spf=pass\r\nARC-Seal: i=1\r\nARC-Message-Signature: i=1\r\n" +
		"DKIM-Signature: v=1\r\nX-Spam-Status: No\r\nX-Stalwart-Seal: z\r\nX-Concord-Inbox: scanned\r\n" +
		"From: a@b.test\r\nSubject: hello" + body)
	assert.Equal(t, id, searchindex.MessageID(delivered), "headers added in transit or by the store are ignored")
	assert.Equal(t, id, searchindex.MessageID([]byte(strings.ReplaceAll(string(plain), "\r\n", "\n"))), "line endings do not matter")

	for name, in := range map[string]string{
		"another subject": "From: a@b.test\r\nSubject: bye" + body,
		"another sender":  "From: c@b.test\r\nSubject: hello" + body,
		"another body":    "From: a@b.test\r\nSubject: hello\r\n\r\nGoodbye\r\n",
	} {
		assert.NotEqual(t, id, searchindex.MessageID([]byte(in)), name)
	}

	malformed := searchindex.MessageID([]byte("Message-ID: not an id\r\nSubject: hello" + body))
	assert.True(t, strings.HasPrefix(malformed, "h"), "a malformed Message-ID is not an identity")
	assert.Equal(t, malformed, searchindex.MessageID([]byte("Message-ID: not an id\r\nReceived: x\r\nSubject: hello"+body)))
}

func TestMessageIDOfUnstructuredInput(t *testing.T) {
	t.Parallel()
	a := searchindex.MessageID([]byte("just some text without headers"))
	b := searchindex.MessageID([]byte("other text"))
	assert.NotEqual(t, a, b, "lines that are not headers still count")
	assert.True(t, search.ValidID(searchindex.MessageID(nil)))
}
