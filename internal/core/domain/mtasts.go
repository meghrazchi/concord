package domain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
)

// MTA-STS policy values (RFC 8461 §3.2, docs/DNS.md "MTA-STS").
const (
	// DefaultMTASTSEnforceAfter is how long after verification a domain's
	// policy stays in mode testing (CONCORD_MTA_STS_ENFORCE_AFTER): long
	// enough for TLS-RPT reports to show that every sender reaches the MX
	// hosts over valid TLS.
	DefaultMTASTSEnforceAfter = 14 * 24 * time.Hour
	// MTASTSTestingMaxAge is max_age in mode testing (one day): a sender's
	// cached copy picks up the switch to enforce within a day even when the
	// customer has not republished the _mta-sts TXT id yet.
	MTASTSTestingMaxAge = 24 * 60 * 60
	// MTASTSEnforceMaxAge is max_age in mode enforce (two weeks, within the
	// RFC 8461 recommendation of weeks).
	MTASTSEnforceMaxAge = 14 * 24 * 60 * 60
)

// MTA-STS modes.
const (
	MTASTSModeTesting = "testing"
	MTASTSModeEnforce = "enforce"
)

// mtastsIDHex is the length of a policy id (RFC 8461 §3.1 allows 1-32
// alphanumeric characters).
const mtastsIDHex = 20

// MTASTSPolicy is the policy served at
// https://mta-sts.<domain>/.well-known/mta-sts.txt.
type MTASTSPolicy struct {
	// Mode is testing or enforce.
	Mode string
	// MX are the MX patterns (the platform's inbound hosts).
	MX []string
	// MaxAge is the cache lifetime in seconds.
	MaxAge int
	// Text is the policy file, CRLF line endings.
	Text string
	// ID is the id of the _mta-sts TXT record: a hash of Text, so it
	// changes exactly when the policy does.
	ID string
}

// MTASTSPolicy returns d's policy at now. It is in mode testing until the
// domain has been verified for MTASTSEnforceAfter, then in mode enforce;
// the MX patterns are the platform's MX hosts (Config.MXHosts), the same
// hosts the DNS plan asks the customer to publish.
func (c Config) MTASTSPolicy(d model.Domain, now time.Time) MTASTSPolicy {
	after := c.MTASTSEnforceAfter
	if after <= 0 {
		after = DefaultMTASTSEnforceAfter
	}
	policy := MTASTSPolicy{Mode: MTASTSModeTesting, MaxAge: MTASTSTestingMaxAge}
	if !d.VerifiedAt.IsZero() && !now.Before(d.VerifiedAt.Add(after)) {
		policy.Mode, policy.MaxAge = MTASTSModeEnforce, MTASTSEnforceMaxAge
	}
	var b strings.Builder
	b.WriteString("version: STSv1\r\nmode: " + policy.Mode + "\r\n")
	for _, host := range c.MXHosts {
		h := strings.ToLower(strings.TrimSuffix(host, "."))
		policy.MX = append(policy.MX, h)
		b.WriteString("mx: " + h + "\r\n")
	}
	b.WriteString("max_age: " + strconv.Itoa(policy.MaxAge) + "\r\n")
	policy.Text = b.String()
	sum := sha256.Sum256([]byte(policy.Text))
	policy.ID = hex.EncodeToString(sum[:])[:mtastsIDHex]
	return policy
}

// mtastsTXT is the value of the _mta-sts TXT record of a policy id.
func mtastsTXT(id string) string { return "v=STSv1; id=" + id }

// mtastsMatches accepts a published _mta-sts record whose version is STSv1
// and whose id is the current policy's (RFC 8461 §3.1: senders refetch the
// policy only when the id changes).
func mtastsMatches(want string) func(string) bool {
	wantID := parseTags(want)["id"]
	return func(got string) bool {
		tags := parseTags(got)
		return strings.EqualFold(strings.TrimSpace(tags["v"]), "STSv1") && strings.TrimSpace(tags["id"]) == wantID
	}
}

// policyServable reports whether the edge may serve d's MTA-STS policy:
// the domain was verified and is not suspended or paused.
func policyServable(d model.Domain) bool {
	if d.VerifiedAt.IsZero() {
		return false
	}
	return d.Status == model.DomainActive || d.Status == model.DomainDegradedDNS
}

// MTASTSPolicyFor returns the policy of the verified domain name for the
// edge's MTA-STS host. It is a platform lookup (the tenant is unknown
// before the domain is found) through ports.DomainStore.LookupDomainByName.
// Errors: model.ErrNotFound for a malformed name, an unknown domain, or one
// that was never verified or is paused or suspended; model.ErrUnavailable
// (wrapped) when the store is down.
func (s *Service) MTASTSPolicyFor(ctx context.Context, name string) (MTASTSPolicy, error) {
	n, err := NormalizeName(name)
	if err != nil || n != name {
		return MTASTSPolicy{}, fmt.Errorf("domain: mta-sts: %w", model.ErrNotFound)
	}
	d, err := s.domains.LookupDomainByName(ctx, n)
	switch {
	case errors.Is(err, model.ErrNotFound):
		return MTASTSPolicy{}, fmt.Errorf("domain: mta-sts: %w", model.ErrNotFound)
	case err != nil:
		return MTASTSPolicy{}, fmt.Errorf("domain: mta-sts lookup: %w", err)
	}
	if !policyServable(d) {
		return MTASTSPolicy{}, fmt.Errorf("domain: mta-sts: %w", model.ErrNotFound)
	}
	return s.cfg.MTASTSPolicy(d, s.clock.Now()), nil
}
