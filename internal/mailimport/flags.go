package mailimport

import "strings"

// preservedFlags are the system flags copied to the destination, in the
// order they are sent. \Deleted and \Recent are not: a message marked for
// deletion should not arrive deleted, and \Recent belongs to the session.
var preservedFlags = []string{`\Seen`, `\Flagged`, `\Answered`, `\Draft`}

// PreservedFlags returns the flags of a source message that are copied, in a
// fixed order and spelled canonically (servers differ in case).
func PreservedFlags(flags []string) []string {
	var kept []string
	for _, wanted := range preservedFlags {
		for _, have := range flags {
			if strings.EqualFold(have, wanted) {
				kept = append(kept, wanted)
				break
			}
		}
	}
	return kept
}
