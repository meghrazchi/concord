package domain

import (
	"strings"

	"golang.org/x/net/publicsuffix"

	"github.com/meghrazchi/concord/internal/core/model"
)

const (
	// MaxNameLen is the maximum length of a normalized domain name.
	MaxNameLen = 253
	// maxRawNameLen bounds the input before normalization.
	maxRawNameLen = 1024
)

// NormalizeName returns the lower-case A-label form of a customer domain
// name without a trailing dot. It rejects malformed names, names longer than
// 253 characters, numeric top-level labels (IP addresses) and public
// suffixes such as "com", "co.uk" or "github.io", which no single customer
// owns.
func NormalizeName(raw string) (string, error) {
	if len(raw) > maxRawNameLen {
		return "", model.Invalid("name", "must be a domain name of at most 253 characters")
	}
	name, err := model.NormalizeDomain(raw)
	if err != nil {
		return "", model.Invalid("name", "must be a valid domain name")
	}
	if len(name) > MaxNameLen {
		return "", model.Invalid("name", "must be a domain name of at most 253 characters")
	}
	tld := name[strings.LastIndexByte(name, '.')+1:]
	if strings.Trim(tld, "0123456789") == "" {
		return "", model.Invalid("name", "must be a domain name, not an IP address")
	}
	if suffix, _ := publicsuffix.PublicSuffix(name); suffix == name {
		return "", model.Invalid("name", "is a public suffix; add a domain you own below it")
	}
	return name, nil
}

// registrable returns the registrable domain (eTLD+1) of host, or host itself
// when it has none.
func registrable(host string) string {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if d, err := publicsuffix.EffectiveTLDPlusOne(host); err == nil {
		return d
	}
	return host
}

// within reports whether name is base or a subdomain of base.
func within(name, base string) bool {
	return base != "" && (name == base || strings.HasSuffix(name, "."+base))
}
