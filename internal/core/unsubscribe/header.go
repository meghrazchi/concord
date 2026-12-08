package unsubscribe

import (
	"bufio"
	"bytes"
	"net/textproto"
	"net/url"
	"strings"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Header field names and the RFC 8058 one-click value.
const (
	HeaderList     = "List-Unsubscribe"
	HeaderListPost = "List-Unsubscribe-Post"
	OneClickValue  = "List-Unsubscribe=One-Click"
)

// PathPrefix is the edge path of an unsubscribe URL: <base>/u/<token>.
const PathPrefix = "/u/"

// maxBaseURL bounds the base URL, so the List-Unsubscribe line stays well
// below the 998-octet limit of RFC 5322 §2.1.1 (a URL cannot be folded).
const maxBaseURL = 200

// Headers adds the platform's List-Unsubscribe headers to outbound mail.
// Only an https URI is published: Concord has no inbound path for
// unsubscribe mail, and RFC 8058 one-click needs the https URI alone.
type Headers struct {
	codec *Codec
	base  string
}

// NewHeaders returns the header builder for the edge at baseURL
// (CONCORD_UNSUBSCRIBE_BASE_URL, for example https://unsub.concord.example).
// allowHTTP accepts an http:// base (development only). Errors:
// model.ErrInvalid for a missing codec or a base URL that is not an
// absolute https URL without path, query or fragment.
func NewHeaders(codec *Codec, baseURL string, allowHTTP bool) (*Headers, error) {
	if codec == nil {
		return nil, model.Invalid("unsubscribe_secrets", "is required")
	}
	u, err := url.Parse(baseURL)
	switch {
	case err != nil, u.Host == "", u.User != nil, u.RawQuery != "", u.Fragment != "",
		u.Path != "" && u.Path != "/", len(baseURL) > maxBaseURL:
		return nil, model.Invalid("unsubscribe_base_url", "must be an absolute URL such as https://unsub.example.com, without a path")
	case u.Scheme == "https", u.Scheme == "http" && allowHTTP:
	default:
		return nil, model.Invalid("unsubscribe_base_url", "must use https")
	}
	return &Headers{codec: codec, base: u.Scheme + "://" + u.Host}, nil
}

// URL returns the one-click URL of t.
func (h *Headers) URL(t Token) (string, error) {
	tok, err := h.codec.Encode(t)
	if err != nil {
		return "", err
	}
	return h.base + PathPrefix + tok, nil
}

// Prepend returns msg with the List-Unsubscribe and List-Unsubscribe-Post
// fields of t prepended. The caller signs the result with DKIM, which covers
// both fields (dkim.SignedHeaders), so neither can be altered or added in
// transit.
func (h *Headers) Prepend(msg []byte, t Token) ([]byte, error) {
	u, err := h.URL(t)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	b.Grow(len(msg) + len(u) + 96)
	b.WriteString(HeaderList + ": <" + u + ">\r\n")
	b.WriteString(HeaderListPost + ": " + OneClickValue + "\r\n")
	b.Write(msg)
	return b.Bytes(), nil
}

// HasListUnsubscribe reports whether the header block of msg contains a
// List-Unsubscribe field (the sender supplied its own). A header block that
// cannot be parsed reports false, so the platform header is added.
func HasListUnsubscribe(msg []byte) bool {
	end := bytes.Index(msg, []byte("\r\n\r\n"))
	if end < 0 {
		end = len(msg)
	} else {
		end += 4
	}
	r := textproto.NewReader(bufio.NewReader(bytes.NewReader(msg[:end])))
	hdr, err := r.ReadMIMEHeader()
	if err != nil && len(hdr) == 0 {
		return false
	}
	for _, v := range hdr.Values(HeaderList) {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}
