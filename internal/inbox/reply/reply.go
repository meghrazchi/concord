// Package reply strips quoted history from the text of a reply, so an
// inbound route can post only what the sender wrote (stripped_text,
// docs/INBOX.md §5). It is a heuristic: it cuts at the first attribution
// line ("On ... wrote:" and its common translations), at mail-client
// separators ("-----Original Message-----", an Outlook "From:" header
// block, a line of underscores) and at a signature delimiter ("-- "), and
// drops lines quoted with ">". The result is never longer than the input.
package reply

import (
	"regexp"
	"strings"
)

// maxLines bounds the lines inspected; the rest of a longer text is
// dropped (a reply worth posting is never that long).
const maxLines = 5000

var (
	// attribution matches "On <date>, <name> wrote:" and the forms common
	// clients produce in other languages.
	attribution = regexp.MustCompile(`(?i)^\s*(on\s.{1,300}\swrote|le\s.{1,300}\sa\s[ée]crit|am\s.{1,300}\sschrieb(\s.{1,200})?|el\s.{1,300}\sescribi[óo]|il\s.{1,300}\sha\sscritto|op\s.{1,300}\sschreef)\s?:\s*$`)
	// separator matches mail-client separators that start quoted history.
	separator = regexp.MustCompile(`(?i)^\s*(-{2,}\s*(original message|forwarded message|ursprüngliche nachricht|message d'origine)\s*-{2,}|_{20,})\s*$`)
	// outlookFrom starts an Outlook-style header block.
	outlookFrom = regexp.MustCompile(`(?i)^\s*\*?(from|von|de):\*?\s`)
	// outlookNext is a header that follows "From:" in such a block.
	outlookNext = regexp.MustCompile(`(?i)^\s*\*?(sent|date|gesendet|envoyé|to|an|à|subject):\*?\s`)
)

// Strip returns text without quoted history and signature, with trailing
// blank lines removed and
// line endings normalized to "\n".
func Strip(text string) string {
	lines := strings.Split(text, "\n")
	if len(lines) > maxLines {
		lines = lines[:maxLines]
	}
	out := make([]string, 0, len(lines))
	for i, line := range lines {
		bare := strings.TrimRight(line, "\r")
		if cutHere(lines, i, bare) {
			break
		}
		if strings.HasPrefix(strings.TrimLeft(bare, " \t"), ">") {
			continue
		}
		out = append(out, bare)
	}
	for len(out) > 0 && strings.TrimSpace(out[len(out)-1]) == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n")
}

// cutHere reports whether line i starts quoted history or the signature.
func cutHere(lines []string, i int, bare string) bool {
	if bare == "-- " || bare == "--" {
		return true
	}
	if len(bare) > 512 {
		return false
	}
	return attribution.MatchString(bare) || separator.MatchString(bare) ||
		twoLineAttribution(lines, i, bare) || outlookHeader(lines, i, bare)
}

// twoLineAttribution matches "On <date>, <name>" then "<address> wrote:".
func twoLineAttribution(lines []string, i int, bare string) bool {
	if i+1 >= len(lines) || !strings.HasPrefix(strings.ToLower(strings.TrimSpace(bare)), "on ") {
		return false
	}
	joined := bare + " " + strings.TrimRight(lines[i+1], "\r")
	return len(joined) <= 1024 && attribution.MatchString(joined)
}

// outlookHeader matches Outlook's "From:" block of quoted history.
func outlookHeader(lines []string, i int, bare string) bool {
	if !outlookFrom.MatchString(bare) {
		return false
	}
	for j := i + 1; j < len(lines) && j <= i+3; j++ {
		if outlookNext.MatchString(strings.TrimRight(lines[j], "\r")) {
			return true
		}
	}
	return false
}
