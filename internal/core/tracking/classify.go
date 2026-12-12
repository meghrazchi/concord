package tracking

import "strings"

// Class is the coarse kind of client behind a tracking request. It is the
// only thing about the client that is stored: no IP address and no
// User-Agent (docs/COMPLIANCE.md).
type Class string

// Request classes.
const (
	// ClassHuman is a request that looks like a person's mail client or
	// browser.
	ClassHuman Class = "human"
	// ClassLikelyBot is a security scanner, link checker, crawler, link
	// preview or HTTP library.
	ClassLikelyBot Class = "likely_bot"
	// ClassPrefetch is a machine open: a mail provider that loads images on
	// the recipient's behalf (Apple Mail Privacy Protection, Gmail and Yahoo
	// image proxies) or a request that says it is a prefetch. It says
	// nothing about whether the message was read.
	ClassPrefetch Class = "prefetch"
)

// Machine reports whether the class is not a person acting.
func (c Class) Machine() bool { return c != ClassHuman }

// MaxUserAgentBytes is how much of a User-Agent is looked at.
const MaxUserAgentBytes = 512

// prefetchAgents mark providers that load images for the recipient.
var prefetchAgents = []string{"googleimageproxy", "ggpht.com", "yahoomailproxy", "yahoo! slurp"}

// botAgents mark scanners, checkers, crawlers, previews and HTTP libraries.
var botAgents = []string{
	"bot", "crawler", "spider", "scanner", "preview", "monitor", "pingdom", "headlesschrome", "phantomjs",
	"curl/", "wget", "python", "go-http-client", "java/", "libwww", "httpclient", "node-fetch", "axios",
	"proofpoint", "mimecast", "barracuda", "forcepoint", "symantec", "trendmicro", "sophos", "fireeye", "safelinks",
	"slackbot", "facebookexternalhit", "twitterbot", "linkedinbot", "whatsapp", "skypeuripreview", "discordbot",
}

// Classify returns the class of a request from its User-Agent and whether
// the request declared itself a prefetch (Purpose, Sec-Purpose or X-Moz
// headers). It is a heuristic: it errs toward calling a request a machine
// when a known provider or scanner signature matches, and an unknown client
// is a person. Apple Mail Privacy Protection fetches with a bare WebKit
// User-Agent (no Safari or Version token), which is also what Apple Mail
// itself sends, so every open from Apple Mail counts as a prefetch.
func Classify(userAgent string, declaredPrefetch bool) Class {
	if declaredPrefetch {
		return ClassPrefetch
	}
	if len(userAgent) > MaxUserAgentBytes {
		userAgent = userAgent[:MaxUserAgentBytes]
	}
	agent := strings.ToLower(strings.TrimSpace(userAgent))
	switch {
	case agent == "":
		return ClassLikelyBot
	case containsAny(agent, prefetchAgents), appleMailAgent(agent):
		return ClassPrefetch
	case containsAny(agent, botAgents):
		return ClassLikelyBot
	default:
		return ClassHuman
	}
}

func appleMailAgent(agent string) bool {
	apple := strings.Contains(agent, "macintosh") || strings.Contains(agent, "iphone") || strings.Contains(agent, "ipad")
	return apple && strings.Contains(agent, "applewebkit") && !strings.Contains(agent, "safari") &&
		!strings.Contains(agent, "version/") && !strings.Contains(agent, "crios") && !strings.Contains(agent, "fxios")
}

func containsAny(s string, markers []string) bool {
	for _, marker := range markers {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}
