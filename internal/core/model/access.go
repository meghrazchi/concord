package model

import (
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

// Organization access controls: what an organization requires of the people
// and keys that reach it (settings security.mfa_required,
// security.sso_required and security.ip_allowlist).

// AnyNetwork is the value of the IP allowlist that restricts nothing.
const AnyNetwork = "any"

// MaxAllowedNetworks bounds the entries of an IP allowlist.
const MaxAllowedNetworks = 64

// AccessRules is what one organization requires.
type AccessRules struct {
	// RequireMFA: members need a second factor.
	RequireMFA bool
	// RequireSSO: members other than owners sign in through the
	// organization's identity provider.
	RequireSSO bool
	// AllowedNetworks are the only addresses console sessions and API keys
	// may come from; empty allows every address.
	AllowedNetworks []netip.Prefix
}

// AllowsAddress reports whether a caller at address may reach the
// organization. With an allowlist, an unknown or unparsable address is
// refused.
func (r AccessRules) AllowsAddress(address string) bool {
	if len(r.AllowedNetworks) == 0 {
		return true
	}
	parsed, err := netip.ParseAddr(address)
	if err != nil {
		return false
	}
	parsed = parsed.Unmap().WithZone("")
	return slices.ContainsFunc(r.AllowedNetworks, func(network netip.Prefix) bool { return network.Contains(parsed) })
}

// ParseNetworks parses an IP allowlist: AnyNetwork, or a comma-separated
// list of addresses and CIDR prefixes. AnyNetwork yields none.
func ParseNetworks(list string) ([]netip.Prefix, error) {
	if strings.TrimSpace(list) == AnyNetwork {
		return nil, nil
	}
	var out []netip.Prefix
	for _, field := range strings.Split(list, ",") {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		network, err := parseNetwork(field)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, network) {
			out = append(out, network)
		}
	}
	if len(out) == 0 || len(out) > MaxAllowedNetworks {
		return nil, Invalid("value", `must be "any" or 1 to `+strconv.Itoa(MaxAllowedNetworks)+" addresses or CIDR prefixes")
	}
	return out, nil
}

func parseNetwork(field string) (netip.Prefix, error) {
	invalid := Invalid("value", "has an entry that is not an IP address or CIDR prefix")
	if !strings.Contains(field, "/") {
		address, err := netip.ParseAddr(field)
		if err != nil || address.Zone() != "" {
			return netip.Prefix{}, invalid
		}
		address = address.Unmap()
		return netip.PrefixFrom(address, address.BitLen()), nil
	}
	network, err := netip.ParsePrefix(field)
	if err != nil || network.Addr().Is4In6() {
		return netip.Prefix{}, invalid
	}
	return network.Masked(), nil
}

// FormatNetworks is the canonical text of an allowlist.
func FormatNetworks(networks []netip.Prefix) string {
	if len(networks) == 0 {
		return AnyNetwork
	}
	texts := make([]string, len(networks))
	for i, network := range networks {
		texts[i] = network.String()
	}
	return strings.Join(texts, ",")
}
