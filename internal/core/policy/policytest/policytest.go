// Package policytest holds reputation fakes for tests of packages that
// build a policy engine but do not exercise its reputation gates. Never use
// it in the composition root: the real engine reads the reputation service.
package policytest

import (
	"context"

	"github.com/meghrazchi/concord/internal/core/model"
)

// Reputation reports every breaker closed and admits every volume.
type Reputation struct{}

// Breaker implements policy.ReputationReader.
func (Reputation) Breaker(_ context.Context, s model.ReputationSubject) (model.Breaker, error) {
	return model.ClosedBreaker(s), nil
}

// AdmitVolume implements policy.ReputationReader.
func (Reputation) AdmitVolume(context.Context, model.OrgID, int) (bool, error) { return true, nil }

// Warmup reports every pool as unmanaged (no warmup caps).
type Warmup struct{}

// DailyCap implements policy.WarmupCaps.
func (Warmup) DailyCap(context.Context, string) (int, bool, error) { return 0, false, nil }
