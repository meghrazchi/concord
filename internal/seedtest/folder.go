package seedtest

import (
	"slices"
	"strings"
)

// Folder labels of the report. A folder that is neither is reported as
// "other:<name>".
const (
	FolderInbox   = "inbox"
	FolderSpam    = "spam"
	FolderMissing = "missing"
)

// Folder is one IMAP mailbox of a seed account with its LIST attributes
// (RFC 6154 SPECIAL-USE flags such as \Junk).
type Folder struct {
	Name       string
	Attributes []string
}

// spamNames are the folder names providers use for junk mail when the server
// sends no \Junk attribute: Gmail "[Gmail]/Spam", Outlook "Junk" and "Junk
// Email", Yahoo "Bulk" ("Bulk Mail"), GMX and iCloud "Spam" and "Junk".
var spamNames = []string{"spam", "junk", "bulk"}

// skippedAttributes mark folders that never hold a placement: they copy or
// hold messages the account itself handled (Gmail's "All Mail" repeats the
// inbox, so a hit there would hide where the message really landed).
var skippedAttributes = []string{`\sent`, `\drafts`, `\trash`, `\all`, `\flagged`, `\noselect`, `\nonexistent`}

// hasAttribute reports whether folder carries attribute (case-insensitive).
func (f Folder) hasAttribute(attribute string) bool {
	return slices.ContainsFunc(f.Attributes, func(have string) bool { return strings.EqualFold(have, attribute) })
}

// Searchable is true when a placement can be found in the folder.
func (f Folder) Searchable() bool {
	for _, attribute := range skippedAttributes {
		if f.hasAttribute(attribute) {
			return false
		}
	}
	return true
}

// isInbox is true for the INBOX folder.
func (f Folder) isInbox() bool { return strings.EqualFold(f.Name, "INBOX") }

// isSpam is true for the junk folder, by attribute or by name.
func (f Folder) isSpam() bool {
	if f.hasAttribute(`\Junk`) {
		return true
	}
	name := strings.ToLower(f.Name)
	return slices.ContainsFunc(spamNames, func(word string) bool { return strings.Contains(name, word) })
}

// Label is the folder as the report names it: "inbox", "spam" or
// "other:<name>" (for example a Gmail "Promotions" label, where IMAP
// exposes one).
func (f Folder) Label() string {
	switch {
	case f.isInbox():
		return FolderInbox
	case f.isSpam():
		return FolderSpam
	default:
		return "other:" + f.Name
	}
}

// searchOrder returns the searchable folders with INBOX first, then the junk
// folders, then the rest: the common outcomes are found with the fewest
// commands.
func searchOrder(folders []Folder) []Folder {
	var inbox, spam, rest []Folder
	for _, folder := range folders {
		switch {
		case !folder.Searchable():
		case folder.isInbox():
			inbox = append(inbox, folder)
		case folder.isSpam():
			spam = append(spam, folder)
		default:
			rest = append(rest, folder)
		}
	}
	return slices.Concat(inbox, spam, rest)
}
