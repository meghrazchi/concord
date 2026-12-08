package contentlint

import (
	"mime"
	"net/mail"
	"net/textproto"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// headers applies the header rules.
func (s *state) headers(h mail.Header, now time.Time) {
	s.from(h.Get("From"))
	s.subject(decodeWords(h.Get("Subject")))
	s.date(h, now)
	s.messageID(h)
}

// decodeWords decodes RFC 2047 encoded-words, keeping the raw value when
// they are malformed or in an unsupported charset.
func decodeWords(v string) string {
	d := new(mime.WordDecoder)
	out, err := d.DecodeHeader(v)
	if err != nil {
		return v
	}
	return out
}

// Subject thresholds.
const (
	capsMinLetters = 8
	capsRatio      = 0.7
	maxExclamation = 2
)

func (s *state) subject(subj string) {
	if hasZeroWidth(subj) {
		s.hit(ZeroWidthText)
	}
	letters, upper := 0, 0
	for _, r := range subj {
		if unicode.IsLetter(r) {
			letters++
			if unicode.IsUpper(r) {
				upper++
			}
		}
	}
	if letters >= capsMinLetters && float64(upper) >= capsRatio*float64(letters) {
		s.hit(SubjectAllCaps)
	}
	if strings.Count(subj, "!") > maxExclamation || strings.Contains(subj, "!!") {
		s.hit(SubjectExclamation)
	}
}

func (s *state) date(h mail.Header, now time.Time) {
	v := h.Get("Date")
	if strings.TrimSpace(v) == "" {
		s.hit(MissingDate)
		return
	}
	t, err := mail.ParseDate(v)
	if err != nil {
		s.hit(DateInvalid)
		return
	}
	if !now.IsZero() && (t.Before(now.Add(-skewLimit)) || t.After(now.Add(skewLimit))) {
		s.hit(DateInvalid)
	}
}

func (s *state) messageID(h mail.Header) {
	v := strings.TrimSpace(h.Get("Message-Id"))
	if v == "" {
		s.hit(MissingMessageID)
		return
	}
	inner, ok := strings.CutPrefix(v, "<")
	inner, closed := strings.CutSuffix(inner, ">")
	_, dom, at := strings.Cut(inner, "@")
	if !ok || !closed || !at || dom == "" || strings.ContainsAny(inner, "<> ") {
		s.hit(MessageIDMismatch)
		return
	}
	if s.fromDom != "" && !sameSite(strings.Trim(dom, "[]"), s.fromDom) {
		s.hit(MessageIDMismatch)
	}
}

// addressInText finds e-mail addresses in a display name.
var addressInText = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@([A-Za-z0-9\-]+(?:\.[A-Za-z0-9\-]+)+)`)

func (s *state) from(v string) {
	a, err := mail.ParseAddress(v)
	if err != nil {
		return
	}
	_, dom, _ := strings.Cut(a.Address, "@")
	s.fromDom = strings.ToLower(dom)
	for _, m := range addressInText.FindAllStringSubmatch(a.Name, maxNameAddresses) {
		if !sameSite(m[1], s.fromDom) {
			s.hit(FromNameSpoof)
			return
		}
	}
}

// maxNameAddresses bounds the addresses checked in one display name.
const maxNameAddresses = 8

// dangerousExtensions are attachment types mail filters and clients block:
// executables, scripts, installers, shortcuts and macro-enabled Office
// files. ClamAV (the scan gate) looks for malware inside every file; this
// list is a file-type policy and does not inspect content.
var dangerousExtensions = map[string]bool{
	".exe": true, ".scr": true, ".com": true, ".pif": true, ".bat": true, ".cmd": true, ".cpl": true,
	".msi": true, ".msp": true, ".msc": true, ".dll": true, ".sys": true, ".hta": true, ".jar": true,
	".js": true, ".jse": true, ".vbs": true, ".vbe": true, ".wsf": true, ".wsh": true, ".ps1": true,
	".psm1": true, ".lnk": true, ".reg": true, ".scf": true, ".inf": true, ".appx": true, ".msix": true,
	".docm": true, ".dotm": true, ".xlsm": true, ".xltm": true, ".xlam": true, ".xlsb": true,
	".pptm": true, ".potm": true, ".ppam": true, ".ppsm": true, ".sldm": true,
}

// dangerousTypes are executable and script media types.
var dangerousTypes = map[string]bool{
	"application/x-msdownload": true, "application/x-msdos-program": true, "application/x-dosexec": true,
	"application/x-executable": true, "application/x-sh": true, "application/hta": true,
	"application/javascript": true, "text/javascript": true, "application/x-javascript": true,
	"application/vnd.ms-word.document.macroenabled.12":           true,
	"application/vnd.ms-excel.sheet.macroenabled.12":             true,
	"application/vnd.ms-powerpoint.presentation.macroenabled.12": true,
}

// attachment applies the attachment rule and reports whether the entity is
// an attachment (whose body is not analyzed).
func (s *state) attachment(h textproto.MIMEHeader, mediaType string, params map[string]string) bool {
	disp, dparams, err := mime.ParseMediaType(h.Get("Content-Disposition"))
	if err != nil {
		disp, dparams = "", nil
	}
	name := dparams["filename"]
	if name == "" {
		name = params["name"]
	}
	// Windows ignores trailing dots and spaces: "invoice.exe. " runs.
	name = strings.TrimRight(decodeWords(name), ". \t")
	if dangerousTypes[mediaType] || dangerousExtensions[strings.ToLower(path.Ext(name))] {
		s.hit(DangerousAttachment)
	}
	return disp == "attachment" || (name != "" && !strings.HasPrefix(mediaType, "multipart/")) ||
		!strings.HasPrefix(mediaType, "text/") && !strings.HasPrefix(mediaType, "multipart/")
}
