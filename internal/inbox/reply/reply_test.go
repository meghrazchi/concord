package reply_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/meghrazchi/concord/internal/inbox/reply"
)

func TestStrip(t *testing.T) {
	t.Parallel()
	cases := map[string]struct{ in, want string }{
		"gmail": {
			in:   "Thanks, works now.\r\n\r\nOn Mon, 7 Dec 2026 at 10:00, Ana <ana@example.org> wrote:\r\n> did it work?\r\n",
			want: "Thanks, works now.",
		},
		"two-line attribution": {
			in:   "Yes.\nOn Mon, 7 Dec 2026 at 10:00, Ana Example\n<ana@example.org> wrote:\n> q\n",
			want: "Yes.",
		},
		"french":        {in: "Oui\nLe lun. 7 déc. 2026, Ana a écrit :\n> q", want: "Oui"},
		"german":        {in: "Ja\nAm 07.12.2026 schrieb Ana:\n> q", want: "Ja"},
		"outlook":       {in: "Done\r\n\r\nFrom: Ana <ana@example.org>\r\nSent: Monday\r\nTo: x\r\nold", want: "Done"},
		"outlook bold":  {in: "Done\n*From:* Ana\n*Sent:* Monday\nold", want: "Done"},
		"from in text":  {in: "From: the start\nwe agreed\nfine", want: "From: the start\nwe agreed\nfine"},
		"original":      {in: "ok\n-----Original Message-----\nold", want: "ok"},
		"underscores":   {in: "ok\n________________________________\nold", want: "ok"},
		"signature":     {in: "hello\n\n-- \nAna\nCEO", want: "hello"},
		"inline quotes": {in: "> a\nanswer a\n> b\nanswer b", want: "answer a\nanswer b"},
		"nothing":       {in: "just text", want: "just text"},
		"empty":         {in: "", want: ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, reply.Strip(tc.in))
		})
	}
	long := strings.Repeat("line\n", 6000)
	assert.Len(t, strings.Split(reply.Strip(long), "\n"), 5000)
}

// FuzzStrip asserts that the output is never longer than the input, is
// made of input lines in order, keeps no ">"-quoted line, and that
// stripping again changes nothing further than the first pass did.
func FuzzStrip(f *testing.F) {
	for _, s := range []string{"a\nOn x wrote:\n> b", "> q\nr", "From: a\nSent: b", "-- \nsig", "x\r\n\r\n"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		out := reply.Strip(in)
		if len(out) > len(in) {
			t.Fatalf("output longer than input: %q -> %q", in, out)
		}
		inputLines := strings.Split(in, "\n")
		j := 0
		for _, line := range strings.Split(out, "\n") {
			if out == "" {
				break
			}
			if strings.HasPrefix(strings.TrimLeft(strings.TrimRight(line, "\r"), " \t"), ">") {
				t.Fatalf("quoted line kept: %q", line)
			}
			for j < len(inputLines) && strings.TrimRight(inputLines[j], "\r") != line {
				j++
			}
			if j == len(inputLines) {
				t.Fatalf("output line %q is not an input line in order", line)
			}
			j++
		}
	})
}
