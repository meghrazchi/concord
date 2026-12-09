// Package bounce classifies delivery failures from their SMTP reply code,
// RFC 3463 enhanced status code and diagnostic text into the classes that
// decide what the platform does about them (docs/DELIVERABILITY.md §4.4):
//
//   - hard: the address does not exist or no longer accepts mail. The
//     recipient is suppressed; an invalid mailbox or domain (5.1.x) is
//     suppressed for every tenant.
//   - soft: a temporary or mailbox-side condition (mailbox full, system
//     busy, timeouts). Retried by the MTA; never suppressed.
//   - block: the receiver refused the sending IP or domain for reputation
//     (blocklists, spam filtering, throttling). Not the recipient's fault:
//     never suppressed, feeds reputation monitoring.
//   - policy: the receiver refused this message for authentication, content
//     or size (DMARC, SPF, message too large, virus). Not suppressed.
//
// The classifier is pure and total: any input yields a class.
package bounce

import (
	"strconv"
	"strings"
)

// Class is the category of a delivery failure.
type Class string

// Classes.
const (
	ClassHard   Class = "hard"
	ClassSoft   Class = "soft"
	ClassBlock  Class = "block"
	ClassPolicy Class = "policy"
)

// Scope says who an address must be suppressed for.
type Scope int

// Suppression scopes.
const (
	// ScopeNone does not suppress.
	ScopeNone Scope = iota
	// ScopeTenant suppresses the address for the sending organization.
	ScopeTenant
	// ScopeGlobal suppresses the address for the sending organization and,
	// platform-wide, for every organization.
	ScopeGlobal
)

// Classification is the result of Classify.
type Classification struct {
	// Class is the failure category.
	Class Class
	// Permanent reports a 5xx (or 5.x.x) failure.
	Permanent bool
	// Enhanced is the normalized enhanced status code used, "" if none.
	Enhanced string
	// Scope is who the recipient is suppressed for.
	Scope Scope
}

// Status is a parsed RFC 3463 enhanced status code class.subject.detail.
type Status struct {
	Class, Subject, Detail int
}

// String formats s as "c.s.d".
func (s Status) String() string {
	return strconv.Itoa(s.Class) + "." + strconv.Itoa(s.Subject) + "." + strconv.Itoa(s.Detail)
}

// ParseStatus parses "c.s.d" (RFC 3463: class 2, 4 or 5, subject and detail
// at most three digits). ok is false for anything else.
func ParseStatus(s string) (Status, bool) {
	parts := strings.Split(strings.TrimSpace(s), ".")
	if len(parts) != 3 {
		return Status{}, false
	}
	var n [3]int
	for i, p := range parts {
		if p == "" || len(p) > 3 {
			return Status{}, false
		}
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 || p[0] == '+' {
			return Status{}, false
		}
		n[i] = v
	}
	if n[0] != 2 && n[0] != 4 && n[0] != 5 {
		return Status{}, false
	}
	return Status{Class: n[0], Subject: n[1], Detail: n[2]}, true
}

// FindStatus returns the first enhanced status code at the start of text
// (after the SMTP code, if any), for replies that carry it only in the text
// ("550 5.1.1 user unknown").
func FindStatus(text string) (Status, bool) {
	fields := strings.Fields(text)
	for i, f := range fields {
		if i > 1 {
			break
		}
		f = strings.TrimSuffix(strings.TrimRight(f, ":,;"), "-")
		if st, ok := ParseStatus(f); ok {
			return st, true
		}
	}
	return Status{}, false
}

// Phrases of the diagnostic text, lower case. They refine replies whose
// codes are ambiguous (a bare 550, or 5.7.1 used for everything).
var (
	unknownUserPhrases = []string{
		"user unknown", "unknown user", "no such user", "no such mailbox", "mailbox not found",
		"mailbox unavailable", "does not exist", "doesn't exist", "recipient not found",
		"recipient address rejected: user", "invalid recipient", "address rejected", "no mailbox",
		"account has been disabled", "account disabled", "mailbox disabled", "unrouteable address",
		"user not found", "not a valid mailbox", "recipient unknown",
	}
	blockPhrases = []string{
		"spamhaus", "blocklist", "blacklist", "block list", "black list", "listed", "dnsbl",
		"rbl", "reputation", "spamcop", "barracuda", "blocked", "poor reputation",
		"too many", "rate limit", "throttl", "temporarily deferred", "try again later",
		"spam", "junk", "abuse", "unsolicited",
	}
	fullPhrases = []string{"mailbox full", "over quota", "quota exceeded", "insufficient storage", "mailbox is full"}
)

func containsAny(s string, phrases []string) bool {
	for _, p := range phrases {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}

// Classify classifies a failure. code is the SMTP reply code (0 when none
// was received, for example a connection timeout); enhanced is the enhanced
// status code if known separately (else it is looked for at the start of
// text); text is the server's diagnostic.
func Classify(code int, enhanced, text string) Classification {
	status, ok := ParseStatus(enhanced)
	if !ok {
		status, ok = FindStatus(text)
	}
	lower := strings.ToLower(text)
	permanent := code >= 500 && code < 600
	if ok && code == 0 {
		permanent = status.Class == 5
	}
	if ok && status.Class == 2 { // a success code on a failure record: trust the reply code
		ok = false
	}
	classification := Classification{Permanent: permanent}
	if ok {
		classification.Enhanced = status.String()
		classification.Class = classifyStatus(status, permanent, lower)
	} else {
		classification.Class = classifyText(permanent, lower)
	}
	if !classification.Permanent && classification.Class == ClassHard {
		classification.Class = ClassSoft // a 4xx never proves the address is gone
	}
	classification.Scope = scope(classification, status, ok)
	return classification
}

func scope(classification Classification, status Status, ok bool) Scope {
	if classification.Class != ClassHard {
		return ScopeNone
	}
	// Bad mailbox, bad domain, bad syntax, null MX: the address is dead
	// for everyone.
	if ok && status.Subject == 1 {
		return ScopeGlobal
	}
	return ScopeTenant
}

// classifyStatus maps an enhanced status code (RFC 3463 §3, RFC 7372).
func classifyStatus(status Status, permanent bool, lower string) Class {
	switch status.Subject {
	case 1: // addressing
		if status.Detail == 7 || status.Detail == 8 { // bad sender address / sender system: our side
			return ClassPolicy
		}
		return hardIfPermanent(permanent)
	case 2: // mailbox status
		return classifyMailbox(status, permanent, lower)
	case 3: // mail system status
		if status.Detail == 4 { // message too big for system
			return ClassPolicy
		}
		return ClassSoft
	case 4: // network and routing
		if status.Detail == 4 && permanent { // unable to route: no MX / bad domain
			return ClassHard
		}
		return ClassSoft
	case 5: // protocol
		return ClassSoft
	case 6: // content and media
		return ClassPolicy
	case 7: // security or policy
		return classifySecurity(status, lower)
	default: // 0 other or undefined
		return classifyText(permanent, lower)
	}
}

// classifyMailbox maps X.2.Y (mailbox status).
func classifyMailbox(st Status, permanent bool, lower string) Class {
	switch {
	case st.Detail == 1: // mailbox disabled
		return hardIfPermanent(permanent)
	case st.Detail == 3: // message too long for mailbox
		return ClassPolicy
	case st.Detail == 0 && containsAny(lower, unknownUserPhrases):
		return hardIfPermanent(permanent)
	default: // 2.0 other, 2.2 mailbox full, 2.4 list expansion
		return ClassSoft
	}
}

func classifySecurity(status Status, lower string) Class {
	switch status.Detail {
	case 1: // delivery not authorized: reputation or policy, decided by text
		switch {
		case containsAny(lower, unknownUserPhrases):
			return ClassHard
		case containsAny(lower, blockPhrases):
			return ClassBlock
		default:
			return ClassPolicy
		}
	case 0, 28: // other security / mail flood (RFC 7372 5.7.28)
		if containsAny(lower, blockPhrases) || status.Detail == 28 {
			return ClassBlock
		}
		return ClassPolicy
	default: // 5.7.23 SPF, 5.7.25 PTR, 5.7.26 DMARC, 5.7.27 null MX sender, …
		return ClassPolicy
	}
}

func hardIfPermanent(permanent bool) Class {
	if permanent {
		return ClassHard
	}
	return ClassSoft
}

// classifyText classifies a reply without a usable enhanced status code.
func classifyText(permanent bool, lower string) Class {
	switch {
	case containsAny(lower, fullPhrases):
		return ClassSoft
	case containsAny(lower, unknownUserPhrases):
		return hardIfPermanent(permanent)
	case containsAny(lower, blockPhrases):
		return ClassBlock
	case permanent:
		return ClassPolicy
	default:
		return ClassSoft
	}
}
