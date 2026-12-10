package mbox_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/inbox/mbox"
)

func TestWriteSeparatesMessages(t *testing.T) {
	t.Parallel()
	var file bytes.Buffer
	first, err := mbox.Write(&file, time.Date(2026, 3, 4, 9, 8, 7, 0, time.UTC), []byte("Subject: one\r\n\r\nHello\r\n"))
	require.NoError(t, err)
	second, err := mbox.Write(&file, time.Date(2026, 12, 25, 23, 0, 0, 0, time.FixedZone("x", 3600)), []byte("Subject: two\n\nNo trailing newline"))
	require.NoError(t, err)

	want := "From MAILER-DAEMON Wed Mar  4 09:08:07 2026\nSubject: one\n\nHello\n\n" +
		"From MAILER-DAEMON Fri Dec 25 22:00:00 2026\nSubject: two\n\nNo trailing newline\n\n"
	assert.Equal(t, want, file.String(), "LF endings, a blank line after each message, receive time in UTC")
	assert.Equal(t, int64(file.Len()), first+second)
}

func TestQuoteFromLines(t *testing.T) {
	t.Parallel()
	cases := map[string]struct{ in, quoted string }{
		"plain":          {"a\nb\n", "a\nb\n"},
		"from line":      {"x\nFrom me\ny\n", "x\n>From me\ny\n"},
		"already quoted": {">From me\n>>From you\n", ">>From me\n>>>From you\n"},
		"first line":     {"From the start\n", ">From the start\n"},
		"not a boundary": {"From:header\nFromage\n >From x\n", "From:header\nFromage\n >From x\n"},
		"crlf":           {"From a\r\nb\r\n", ">From a\nb\n"},
		"no newline":     {"From a", ">From a\n"},
		"empty":          {"", "\n"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.quoted, string(mbox.Quote([]byte(tc.in))))
		})
	}
}

func TestNoMessageLineLooksLikeABoundary(t *testing.T) {
	t.Parallel()
	hostile := "Subject: x\n\nFrom evil Sat Jan  1 00:00:00 2000\nFrom MAILER-DAEMON Sat Jan  1 00:00:00 2000\n"
	var file bytes.Buffer
	_, err := mbox.Write(&file, time.Unix(0, 0), []byte(hostile))
	require.NoError(t, err)
	boundaries := 0
	for line := range strings.SplitSeq(file.String(), "\n") {
		if strings.HasPrefix(line, "From ") {
			boundaries++
		}
	}
	assert.Equal(t, 1, boundaries, "only the separator of the message starts with From ")
}

func FuzzQuoteRoundTrips(f *testing.F) {
	for _, seed := range []string{"", "From a\n", ">From a\r\n", "x\n\nFrom y", ">>>From", "From \n>From \n", "\r\n\r\nFrom z\r\n"} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		quoted := mbox.Quote(raw)
		for line := range bytes.SplitSeq(quoted, []byte("\n")) {
			if bytes.HasPrefix(line, []byte("From ")) {
				t.Fatalf("a quoted line starts with From : %q", line)
			}
		}
		want := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
		if len(want) == 0 || want[len(want)-1] != '\n' {
			want = append(want, '\n')
		}
		if got := mbox.Unquote(quoted); !bytes.Equal(got, want) {
			t.Fatalf("round trip lost data: got %q, want %q", got, want)
		}
	})
}
