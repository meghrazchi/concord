package webmail_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/webmail"
)

func TestValidateSieveAccepts(t *testing.T) {
	t.Parallel()
	tests := map[string]string{
		"empty":    ``,
		"keep":     `keep;`,
		"fileinto": "require [\"fileinto\"];\nif header :contains \"subject\" \"invoice\" { fileinto \"Invoices\"; stop; }",
		"flags":    `require ["imap4flags"]; addflag "\\Seen"; setflag ["\\Flagged"];`,
		"vacation": `require ["vacation"]; vacation :days 7 :subject "Away" "I am out of the office.";`,
		"variables and regex": `require ["variables", "regex"];
if header :regex "from" "^(.*)@example\\.com$" { set "who" "${1}"; }`,
		"elsif and else":      `if size :over 1M { discard; } elsif exists "x-spam" { discard; } else { keep; }`,
		"allof anyof not":     `if allof (not exists "x", anyof (true, false)) { keep; }`,
		"hash comment":        "# redirect \"a@b.test\";\nkeep;",
		"bracket comment":     `/* redirect "a@b.test"; */ keep;`,
		"words inside string": `if header :contains "subject" "redirect notify reject" { keep; }`,
		"escaped quote":       `if header :is "subject" "say \"redirect\"" { keep; }`,
		"upper case commands": `KEEP;`,
		"uppercase extension": `require ["FILEINTO"]; fileinto "Spam";`,
		"text in a string":    `if header :is "subject" "text:" { keep; }`,
	}
	for name, script := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.NoError(t, webmail.ValidateSieve([]byte(script)))
		})
	}
}

func TestValidateSieveRefuses(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		script string
		kind   webmail.SieveErrorKind
		detail string
	}{
		"redirect":                  {`redirect "x@evil.test";`, webmail.SieveForbidden, "redirect"},
		"redirect copy":             {`redirect :copy "x@evil.test";`, webmail.SieveForbidden, "redirect"},
		"redirect after a comment":  {"# keep\nredirect \"x@evil.test\";", webmail.SieveForbidden, "redirect"},
		"redirect in a block":       {`if true { redirect "x@evil.test"; }`, webmail.SieveForbidden, "redirect"},
		"redirect in upper case":    {`REDIRECT "x@evil.test";`, webmail.SieveForbidden, "redirect"},
		"redirect after a comment2": {`/* x */ redirect "x@evil.test";`, webmail.SieveForbidden, "redirect"},
		"reject":                    {`reject "no";`, webmail.SieveForbidden, "bounce"},
		"ereject":                   {`ereject "no";`, webmail.SieveForbidden, "bounce"},
		"notify":                    {`notify :message "x" "mailto:x@evil.test";`, webmail.SieveForbidden, "notify"},
		"include":                   {`include "global";`, webmail.SieveForbidden, "include"},
		"execute":                   {`execute "ls";`, webmail.SieveForbidden, "execute"},
		"unknown command":           {`frobnicate;`, webmail.SieveForbidden, "frobnicate"},
		"multi-line text":           {"vacation text:\nhello\n.\n;", webmail.SieveForbidden, "multi-line"},
		"unknown extension":         {`require ["enotify"];`, webmail.SieveForbidden, "enotify"},
		"unknown extension in list": {`require ["fileinto", "include"];`, webmail.SieveForbidden, "include"},
		"unterminated string":       {`keep "abc`, webmail.SieveSyntax, "string"},
		"dangling escape":           {`keep "abc\`, webmail.SieveSyntax, "string"},
		"unterminated comment":      {`/* keep;`, webmail.SieveSyntax, "comment"},
		"stray character":           {`keep @;`, webmail.SieveSyntax, "character"},
		"unopened block":            {`}`, webmail.SieveSyntax, "closed"},
		"unclosed block":            {`if true {`, webmail.SieveSyntax, "closed"},
		"nameless tag":              {`keep : ;`, webmail.SieveSyntax, "tag"},
		"NUL":                       {"keep;\x00", webmail.SieveSyntax, "UTF-8"},
		"not UTF-8":                 {"keep \"\xff\";", webmail.SieveSyntax, "UTF-8"},
		"too large":                 {strings.Repeat(" ", webmail.MaxSieveScriptBytes+1), webmail.SieveTooLarge, "bytes"},
		"too deep":                  {strings.Repeat("if true {", 17) + strings.Repeat("}", 17), webmail.SieveTooLarge, "nested"},
		"too many tokens":           {strings.Repeat("keep;", 11000), webmail.SieveTooLarge, "tokens"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := webmail.ValidateSieve([]byte(tc.script))
			require.Error(t, err)
			sieveErr, ok := webmail.AsSieveError(err)
			require.True(t, ok)
			assert.Equal(t, tc.kind, sieveErr.Kind)
			assert.Contains(t, sieveErr.Detail, tc.detail)
			assert.Contains(t, sieveErr.Error(), string(tc.kind))
		})
	}
	_, ok := webmail.AsSieveError(assert.AnError)
	assert.False(t, ok)
}

func TestValidateSieveRefusalNeverEchoesScriptText(t *testing.T) {
	t.Parallel()
	err := webmail.ValidateSieve([]byte("require [\"secret-token\\\"\\n x@y.test\"];"))
	sieveErr, ok := webmail.AsSieveError(err)
	require.True(t, ok)
	assert.NotContains(t, sieveErr.Detail, "@")
	assert.NotContains(t, sieveErr.Detail, "\n")
}

var forbiddenSieveWord = regexp.MustCompile(`(?i)\b(redirect|reject|ereject|notify|include|execute)\b`)

func FuzzValidateSieve(f *testing.F) {
	f.Add([]byte(`require ["fileinto"]; if header :contains "subject" "x" { fileinto "A"; }`))
	f.Add([]byte(`redirect "a@b.test";`))
	f.Add([]byte("# c\nkeep; /* x */ vacation \"hi\";"))
	f.Add([]byte("vacation text:\nx\n.\n;"))
	f.Fuzz(func(t *testing.T, script []byte) {
		err := webmail.ValidateSieve(script)
		if err != nil {
			sieveErr, ok := webmail.AsSieveError(err)
			require.True(t, ok, "only SieveError is returned")
			require.NotEmpty(t, sieveErr.Detail)
			return
		}
		// An accepted script that has no string and no comment can name no
		// command that sends mail or runs code.
		if !strings.ContainsAny(string(script), `"#/`) {
			require.False(t, forbiddenSieveWord.Match(script), "accepted: %q", script)
		}
		require.LessOrEqual(t, len(script), webmail.MaxSieveScriptBytes)
	})
}
