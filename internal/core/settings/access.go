package settings

import (
	"context"
	"fmt"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/platform/clientip"
)

// The security settings as access rules, and the validation of the IP
// allowlist.

func normalizeNetworks(list string) (string, error) {
	networks, err := model.ParseNetworks(list)
	if err != nil {
		return "", fmt.Errorf("allowlist: %w", err)
	}
	return model.FormatNetworks(networks), nil
}

// keepsTheCallerAllowed refuses an allowlist that would lock out the address
// the change comes from. A call with no known address (a test, a job) is
// not guarded.
func keepsTheCallerAllowed(ctx context.Context, value any) error {
	address := clientip.From(ctx)
	if address == "" {
		return nil
	}
	networks, err := model.ParseNetworks(asString(value))
	if err != nil {
		return fmt.Errorf("allowlist: %w", err)
	}
	if !(model.AccessRules{AllowedNetworks: networks}).AllowsAddress(address) {
		return model.Invalid("value", "the list does not include the address this change comes from ("+address+"), which would lock you out")
	}
	return nil
}

// AccessRules reads what organization orgID requires of the people and keys
// that reach it. A stored allowlist that no longer parses is an error, never
// an open door. It runs on every authenticated request, so it reads only the
// cached values: the security settings have no plan layer, and a change made
// on another replica applies within CacheTTL. Errors: ErrUnavailable when
// the stores fail.
func (s *Service) AccessRules(ctx context.Context, orgID model.OrgID) (model.AccessRules, error) {
	org := model.Organization{ID: orgID}
	var rules model.AccessRules
	for key, target := range map[string]*bool{KeyMFARequired: &rules.RequireMFA, KeySSORequired: &rules.RequireSSO} {
		effective, err := s.Effective(ctx, org, key)
		if err != nil {
			return model.AccessRules{}, err
		}
		required, ok := effective.Value.(bool)
		if !ok {
			return model.AccessRules{}, fmt.Errorf("settings: %q is not a bool: %w", key, model.ErrInvalid)
		}
		*target = required
	}
	allowlist, err := s.Effective(ctx, org, KeyIPAllowlist)
	if err != nil {
		return model.AccessRules{}, err
	}
	if rules.AllowedNetworks, err = model.ParseNetworks(asString(allowlist.Value)); err != nil {
		return model.AccessRules{}, fmt.Errorf("settings: %q: %w", KeyIPAllowlist, err)
	}
	return rules, nil
}
