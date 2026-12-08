// Package contentlint is the built-in content lint of the Mail Core
// (ADR-023 "policy v2", docs/DELIVERABILITY.md §3). It scores an assembled
// RFC 5322 message for well-known spam and deliverability defects: every
// rule has a stable code, a weight and a plain-language fix, and a
// message's score is the sum of the weights of the distinct rules it
// breaks.
//
// The lint is deterministic, pure Go and makes no network call, so it can
// run on every message on the hot path. Its work is bounded by Limits (MIME
// parts and depth, HTML bytes, tokens, element depth and links); content
// past a bound is not analyzed and the message gets the CONTENT_TOO_COMPLEX
// finding instead, so a sender cannot hide a defect behind the bounds.
// Findings never carry message content: only codes and counts.
package contentlint

import "slices"

// Code is the stable identifier of a lint rule. Codes are part of the public
// API (problem documents, the lint endpoint, SMTP replies); never rename one.
type Code string

// Rule codes.
const (
	// HTMLNoTextPart: an HTML message without a text/plain alternative.
	HTMLNoTextPart Code = "HTML_NO_TEXT_PART"
	// ImageOnly: images with (almost) no text.
	ImageOnly Code = "IMAGE_ONLY"
	// LowTextImageRatio: little text per image.
	LowTextImageRatio Code = "LOW_TEXT_IMAGE_RATIO"
	// ImageNoAlt: an image without alt text.
	ImageNoAlt Code = "IMAGE_NO_ALT"
	// URLShortener: a link through a public URL shortener.
	URLShortener Code = "URL_SHORTENER"
	// LinkDomainMismatch: link text shows another domain than its target.
	LinkDomainMismatch Code = "LINK_DOMAIN_MISMATCH"
	// IPLiteralURL: a link to a raw IP address.
	IPLiteralURL Code = "IP_LITERAL_URL"
	// DangerousURLScheme: a javascript:, vbscript: or data: URL.
	DangerousURLScheme Code = "DANGEROUS_URL_SCHEME"
	// HTMLScript: a script element or an event-handler attribute.
	HTMLScript Code = "HTML_SCRIPT"
	// HTMLForm: a form or form control.
	HTMLForm Code = "HTML_FORM"
	// HTMLEmbed: an iframe, frame, object, embed or applet.
	HTMLEmbed Code = "HTML_EMBED"
	// SubjectAllCaps: a subject written mostly in capitals.
	SubjectAllCaps Code = "SUBJECT_ALL_CAPS"
	// SubjectExclamation: a subject with repeated exclamation marks.
	SubjectExclamation Code = "SUBJECT_EXCLAMATION"
	// HTMLTooLarge: an HTML part above Gmail's clipping size.
	HTMLTooLarge Code = "HTML_TOO_LARGE"
	// MissingDate: no Date header.
	MissingDate Code = "MISSING_DATE"
	// DateInvalid: a Date header that cannot be parsed or is far off.
	DateInvalid Code = "DATE_INVALID"
	// MissingMessageID: no Message-ID header.
	MissingMessageID Code = "MISSING_MESSAGE_ID"
	// MessageIDMismatch: a malformed Message-ID or one on another domain.
	MessageIDMismatch Code = "MESSAGE_ID_MISMATCH"
	// FromNameSpoof: the From display name shows an address on another
	// domain.
	FromNameSpoof Code = "FROM_NAME_SPOOF"
	// ZeroWidthText: invisible zero-width characters in the subject or text.
	ZeroWidthText Code = "ZERO_WIDTH_TEXT"
	// MixedScriptDomain: a link domain mixing writing systems (homoglyphs).
	MixedScriptDomain Code = "MIXED_SCRIPT_DOMAIN"
	// HiddenLink: a link inside hidden content.
	HiddenLink Code = "HIDDEN_LINK"
	// TrackingPixelOnly: an HTML body that is only a tracking pixel.
	TrackingPixelOnly Code = "TRACKING_PIXEL_ONLY"
	// DangerousAttachment: an executable, script or macro-enabled attachment.
	DangerousAttachment Code = "DANGEROUS_ATTACHMENT"
	// MIMEMalformed: the MIME structure cannot be parsed.
	MIMEMalformed Code = "MIME_MALFORMED"
	// ContentTooComplex: part of the message exceeded the lint's bounds and
	// was not analyzed.
	ContentTooComplex Code = "CONTENT_TOO_COMPLEX"
)

// Rule describes one lint rule.
type Rule struct {
	// Code is the stable identifier.
	Code Code
	// Weight is added to the score once when the rule fires.
	Weight float64
	// Summary says what the rule found, in plain language.
	Summary string
	// Fix says how to change the message.
	Fix string
}

// rules is the rule table, in documentation order (docs/DELIVERABILITY.md
// §3). Weights: 10 refuses for every trust tier with the default
// thresholds, 5 refuses on probation and warns otherwise, 3 warns.
var rules = []Rule{
	{
		DangerousAttachment, 10, "An attachment is an executable, script or macro-enabled Office file.",
		"Remove the attachment and link to the file on your own site instead; send documents as PDF or macro-free Office files.",
	},
	{
		DangerousURLScheme, 5, "A link or image uses a javascript:, vbscript: or data: URL.",
		"Use only https:// (or mailto:) links; mail clients block script URLs and filters treat them as phishing.",
	},
	{
		HTMLScript, 5, "The HTML contains a script element or an event-handler attribute (onclick, onload, ...).",
		"Remove scripts and on* attributes: no mail client runs them and filters treat them as an attack.",
	},
	{
		LinkDomainMismatch, 4, "A link's visible text shows a different domain than the address it opens.",
		"Make the link text match the link target, or use descriptive text instead of a web address.",
	},
	{
		FromNameSpoof, 4, "The From display name contains an e-mail address on another domain than the sender.",
		"Use a plain name (for example \"Acme Billing\") as the display name, never an address.",
	},
	{
		MixedScriptDomain, 4, "A link domain mixes writing systems (for example Latin and Cyrillic look-alike letters).",
		"Link only to your own domains, written in a single script.",
	},
	{
		URLShortener, 3, "A link goes through a public URL shortener.",
		"Link directly to the destination, or use a tracking domain of your own (links.<your domain>).",
	},
	{
		IPLiteralURL, 3, "A link points to a raw IP address instead of a domain.",
		"Link to a domain name you own.",
	},
	{
		HTMLForm, 3, "The HTML contains a form or form controls.",
		"Remove the form and link to a page on your site where the recipient can fill it in.",
	},
	{
		HTMLEmbed, 3, "The HTML embeds an iframe, frame, object, embed or applet.",
		"Remove embedded content; link to it instead.",
	},
	{
		HiddenLink, 3, "A link sits inside content hidden with CSS (display:none, visibility:hidden, zero size or opacity).",
		"Remove hidden links; every link must be visible to the reader.",
	},
	{
		ImageOnly, 3, "The HTML is (almost) only images, with very little text.",
		"Add the message as real text next to the images; filters cannot read text inside images.",
	},
	{
		ContentTooComplex, 3, "Part of the message exceeds the lint's limits (parts, nesting, size or links) and could not be checked.",
		"Simplify the message: fewer MIME parts, less nesting, less HTML and fewer links.",
	},
	{
		HTMLNoTextPart, 2, "The HTML message has no text/plain alternative.",
		"Add a text/plain part (multipart/alternative); the REST API and MCP tools generate one when text is empty.",
	},
	{
		ZeroWidthText, 2, "The subject or text contains invisible zero-width characters.",
		"Remove zero-width characters; filters treat them as obfuscation.",
	},
	{
		TrackingPixelOnly, 2, "The HTML body contains nothing but a tracking pixel.",
		"Add real content to the message.",
	},
	{
		MIMEMalformed, 2, "The MIME structure of the message cannot be parsed.",
		"Build the message with a standard MIME library (multipart boundaries, Content-Type and Content-Transfer-Encoding).",
	},
	{
		SubjectAllCaps, 1.5, "The subject is written mostly in capital letters.",
		"Write the subject in sentence case.",
	},
	{
		HTMLTooLarge, 1, "An HTML part is larger than 102 KB; Gmail clips it and hides the rest.",
		"Shrink the HTML below 102 KB: inline less CSS, remove comments and unused markup.",
	},
	{
		SubjectExclamation, 1, "The subject repeats exclamation marks.",
		"Use at most one exclamation mark in the subject.",
	},
	{
		LowTextImageRatio, 1, "The HTML has little text for the number of images it shows.",
		"Add more text, or use fewer images.",
	},
	{
		MissingDate, 1, "The message has no Date header.",
		"Add a Date header (RFC 5322); the REST API adds one automatically.",
	},
	{
		DateInvalid, 1, "The Date header cannot be parsed or is more than a day away from now.",
		"Set the Date header to the current time in RFC 5322 format.",
	},
	{
		MissingMessageID, 1, "The message has no Message-ID header.",
		"Add a Message-ID header on your sending domain; the REST API adds one automatically.",
	},
	{
		MessageIDMismatch, 0.5, "The Message-ID is malformed or not on the sending domain.",
		"Generate Message-IDs as <unique@your sending domain>.",
	},
	{
		ImageNoAlt, 0.5, "An image has no alt text.",
		"Give every image an alt attribute describing it.",
	},
}

var ruleIndex = func() map[Code]Rule {
	m := make(map[Code]Rule, len(rules))
	for _, r := range rules {
		m[r.Code] = r
	}
	return m
}()

// Rules returns every rule in documentation order. The slice is a copy.
func Rules() []Rule { return slices.Clone(rules) }

// Lookup returns the rule with code c.
func Lookup(c Code) (Rule, bool) {
	r, ok := ruleIndex[c]
	return r, ok
}
