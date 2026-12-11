package domain

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"fmt"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/core/model"
)

// CNAME-delegated DKIM (docs/DNS.md, "CNAME-delegated DKIM"). The customer
// publishes <selector>._domainkey.<domain> CNAME <selector>.<label>._dk.<zone>
// once per selector; Concord publishes and rotates the TXT key records
// below <label>._dk.<zone> in its own zone, so a rotation needs no change
// in the customer's DNS.

const (
	// maxDNSLabelLen is the longest DNS label (RFC 1035).
	maxDNSLabelLen = 63
	// hashedLabelLen is the length of the hashed form of a domain label: 32
	// base32 characters carry 160 bits of SHA-256.
	hashedLabelLen = 32
)

// delegatedSlots are the base selectors of delegated domains. A delegated
// domain alternates between them on every rotation: the customer
// publishes the CNAMEs of both once (the one that does not sign yet is
// optional in the plan), so the next rotation needs nothing from them.
var delegatedSlots = [...]string{"c1", "c2"}

var labelEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// DelegatedLabel encodes a normalized customer domain name into the one
// DNS label below _dk that holds its DKIM keys. The encoding is
// deterministic, never longer than 63 octets and collision-free:
//
//   - a name of at least two labels, each made only of letters and digits,
//     that fits is the readable form with the dots replaced by hyphens
//     ("acme.com" is "acme-com"). The mapping is reversible, because a
//     hyphen in the result can only be a separator;
//   - every other name (a hyphen anywhere, an IDN A-label, a name that is
//     too long) is the hashed form: 32 base32 characters of its SHA-256.
//     It has no hyphen, so it can never equal a readable form, and two
//     different names share it only with a 2^-160 chance.
//
// So "a-b.com" (hashed) and "a.b-com" (hashed) differ, and neither equals
// "a-b-com" (the readable form of "a.b.com"). Input is lower-cased and trailing dots are ignored.
func DelegatedLabel(name string) string {
	name = strings.ToLower(strings.TrimRight(name, "."))
	if readable(name) {
		return strings.ReplaceAll(name, ".", "-")
	}
	sum := sha256.Sum256([]byte(name))
	return labelEncoding.EncodeToString(sum[:])[:hashedLabelLen]
}

// readable reports whether name has the readable form: at most 63 octets,
// at least two labels, every label non-empty letters and digits.
func readable(name string) bool {
	if len(name) > maxDNSLabelLen {
		return false
	}
	labels := strings.Split(name, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if label == "" || strings.Trim(label, "abcdefghijklmnopqrstuvwxyz0123456789") != "" {
			return false
		}
	}
	return true
}

// DelegationEnabled reports whether the platform publishes delegated DKIM
// keys (CONCORD_DNS_DKIM_ZONE is set).
func (c Config) DelegationEnabled() bool { return c.DelegatedZone != "" }

// delegates reports whether domain's DKIM records are delegated: its mode says
// so and the platform has a _dk zone.
func (c Config) delegates(domain model.Domain) bool {
	return domain.DKIMMode.Effective() == model.DKIMModeDelegated && c.DelegationEnabled()
}

// DelegatedScope returns the name below which Concord publishes domain's DKIM
// keys: <label>._dk.<platform zone>. It is empty when delegation is off.
func (c Config) DelegatedScope(domain model.Domain) string {
	if !c.DelegationEnabled() {
		return ""
	}
	return DelegatedLabel(domain.Name) + "." + c.DelegatedZone
}

// delegatedTarget is the name a delegated selector's CNAME points at.
func (c Config) delegatedTarget(domain model.Domain, selector string) string {
	return selector + "." + c.DelegatedScope(domain)
}

// DelegatedKeys returns the TXT records Concord publishes in its _dk zone
// for domain: one per key that is not erased, pending and retired keys included
// (a retired key stays published while mail signed with it is in flight).
// It is empty unless domain's DKIM records are delegated.
func (c Config) DelegatedKeys(domain model.Domain, keys []model.DKIMKey) []model.DNSRecord {
	if !c.delegates(domain) {
		return nil
	}
	var out []model.DNSRecord
	for i := range keys {
		k := &keys[i]
		if k.Erased() {
			continue
		}
		out = append(out, model.DNSRecord{
			Purpose: model.DNSDKIM, Type: model.DNSTypeTXT, Name: c.delegatedTarget(domain, k.Selector),
			Value: dkimValue(k.Algorithm, k.PublicKey), TTL: c.TTL, Required: k.Status == model.DKIMKeyActive,
		})
	}
	return out
}

// delegatedRecord is the customer's CNAME of key k.
func (c Config) delegatedRecord(domain model.Domain, k *model.DKIMKey) model.DNSRecord {
	return model.DNSRecord{
		Purpose: model.DNSDKIM, Type: model.DNSTypeCNAME, Name: k.Selector + "." + dkimLabel + "." + domain.Name,
		Value: c.delegatedTarget(domain, k.Selector), TTL: c.TTL, Required: k.Status == model.DKIMKeyActive,
		DKIMKey: dkimValue(k.Algorithm, k.PublicKey),
	}
}

// standbyRecords are the optional CNAMEs of the selectors the next rotation
// will use, so the customer publishes them with the others and a rotation
// never needs them to act. There are none while a key set is pending (its
// own CNAMEs are in the plan) or when both slots are taken.
func (c Config) standbyRecords(domain model.Domain, keys []model.DKIMKey) []model.DNSRecord {
	if len(withStatus(keys, model.DKIMKeyPending)) > 0 {
		return nil
	}
	base, ok := nextDelegatedBase(keys)
	if !ok {
		return nil
	}
	var out []model.DNSRecord
	for _, alg := range []model.DKIMAlgorithm{model.DKIMRSASHA256, model.DKIMEd25519SHA256} {
		selector := selectorFor(base, alg)
		out = append(out, model.DNSRecord{
			Purpose: model.DNSDKIM, Type: model.DNSTypeCNAME, Name: selector + "." + dkimLabel + "." + domain.Name,
			Value: c.delegatedTarget(domain, selector), TTL: c.TTL,
		})
	}
	return out
}

// nextDelegatedBase returns the first slot (delegatedSlots) none of whose
// selectors a key that is not erased uses. An erased key's selector is
// free: its record left the zone and its private key is gone.
func nextDelegatedBase(keys []model.DKIMKey) (string, bool) {
	used := map[string]bool{}
	for i := range keys {
		if !keys[i].Erased() {
			used[keys[i].Selector] = true
		}
	}
	for _, base := range delegatedSlots {
		if !used[selectorFor(base, model.DKIMRSASHA256)] && !used[selectorFor(base, model.DKIMEd25519SHA256)] {
			return base, true
		}
	}
	return "", false
}

// KeyZone publishes the DKIM key records of delegated domains in the
// platform's _dk zone (dnsprovider.KeyZone).
type KeyZone interface {
	// SyncDelegatedKeys makes the zone hold exactly the TXT records of want
	// below scope (<label>._dk.<zone>, one label per selector): it
	// appends the missing ones and deletes the others. Nothing outside
	// scope is touched. An empty want withdraws every record of the scope.
	// Errors are secret-free provider failures (model.DNSProviderError).
	SyncDelegatedKeys(ctx context.Context, scope string, want []model.DNSRecord) error
}

// Sources of a _dk publish (concord_dkim_delegated_publishes_total{source}).
const (
	sourceRotation = "rotation"
	sourceDrift    = "drift"
	sourceSwitch   = "switch"
)

// publishDelegatedKeys makes the _dk zone hold domain's key records. It does
// nothing for a direct domain or without a KeyZone, counts the outcome and
// returns the failure (without domain names: the provider error is a
// code).
func (s *Service) publishDelegatedKeys(ctx context.Context, domain model.Domain, keys []model.DKIMKey, source string) error {
	if s.keyZone == nil || !s.cfg.delegates(domain) {
		return nil
	}
	return s.syncKeyZone(ctx, domain, s.cfg.DelegatedKeys(domain, keys), source)
}

// withdrawDelegatedKeys removes every _dk record of domain (the domain went back
// to direct DKIM).
func (s *Service) withdrawDelegatedKeys(ctx context.Context, domain model.Domain, source string) error {
	if s.keyZone == nil || !s.cfg.DelegationEnabled() {
		return nil
	}
	return s.syncKeyZone(ctx, domain, nil, source)
}

func (s *Service) syncKeyZone(ctx context.Context, domain model.Domain, want []model.DNSRecord, source string) error {
	attr := metric.WithAttributes(attribute.String("source", source))
	if err := s.keyZone.SyncDelegatedKeys(ctx, s.cfg.DelegatedScope(domain), want); err != nil {
		s.metrics.delegatedFailures.Add(ctx, 1, attr)
		return fmt.Errorf("domain: publish delegated dkim keys: %w", err)
	}
	s.metrics.delegatedPublishes.Add(ctx, 1, attr)
	return nil
}

// repairDelegatedKeys is the drift loop's part of delegated DKIM: when a key
// record Concord owns in the _dk zone is missing or differs, it publishes
// the zone again. The lookups cost nothing in the provider API; the zone is
// read only when there is something to repair. It never writes the
// customer's zone.
func (s *Service) repairDelegatedKeys(ctx context.Context, domain model.Domain, keys []model.DKIMKey) error {
	if s.keyZone == nil || !s.cfg.delegates(domain) {
		return nil
	}
	owned := s.cfg.DelegatedKeys(domain, keys)
	lookupCtx, cancel := context.WithTimeout(ctx, VerifyTimeout)
	defer cancel()
	checks := newChecker(s.resolver, s.cfg, s.clock.Now()).checkAll(lookupCtx, owned)
	for i := range checks {
		if st := checks[i].Status; st == model.DNSCheckMissing || st == model.DNSCheckMismatch {
			return s.publishDelegatedKeys(ctx, domain, keys, sourceDrift)
		}
	}
	return nil
}
