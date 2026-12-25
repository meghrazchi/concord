package billingaccount

import (
	"context"
	"errors"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/meghrazchi/concord/internal/billing"
	"github.com/meghrazchi/concord/internal/core/model"
)

// maxConsecutiveFailures ends a cross-tenant pass early: a provider that
// fails this many organizations in a row is down.
const maxConsecutiveFailures = 5

var errProviderDown = errors.New("billingaccount: the provider failed repeatedly; the pass stopped")

// hasCustomers reports a provider that keeps customers of its own (it hosts
// pages); an export file has none to create.
func (s *Service) hasCustomers() bool {
	_, ok := s.deps.Provider.(billing.HostedPages)
	return ok
}

// ProvisionCustomer creates the provider's customer of one organization, at
// signup. It is idempotent and does nothing for a driver without customers.
// A failure is not fatal for the caller: ProvisionMissing retries.
func (s *Service) ProvisionCustomer(ctx context.Context, orgID model.OrgID) error {
	if !s.hasCustomers() {
		return nil
	}
	org, err := s.deps.Orgs.GetOrganization(ctx, orgID)
	if err != nil {
		s.countProvision(ctx, "error")
		return fmt.Errorf("billingaccount: provision: %w", err)
	}
	if _, err := s.ensureCustomer(ctx, org); err != nil {
		s.countProvision(ctx, "error")
		return err
	}
	s.countProvision(ctx, "ok")
	return nil
}

// ProvisionResult is what one provisioning pass did.
type ProvisionResult struct {
	Created, Failed int
}

// ProvisionMissing creates the customer of every organization that has none:
// those whose signup could not reach the provider, and those that existed
// before billing was turned on.
func (s *Service) ProvisionMissing(ctx context.Context) (ProvisionResult, error) {
	var result ProvisionResult
	if !s.hasCustomers() {
		return result, nil
	}
	after := model.OrgID("")
	consecutive := 0
	for {
		page, err := s.deps.Store.ListUnprovisionedBillingOrganizations(ctx, s.deps.Provider.Name(), after, statePageSize)
		if err != nil {
			return result, fmt.Errorf("billingaccount: list organizations without a customer: %w", err)
		}
		for _, orgID := range page {
			created, err := s.provision(ctx, orgID)
			if err != nil {
				result.Failed++
				s.countProvision(ctx, "error")
				s.log.WarnContext(ctx, "billing customer provisioning failed", "org_id", orgID, "error", err)
				consecutive++
				if consecutive >= maxConsecutiveFailures {
					return result, errProviderDown
				}
				continue
			}
			consecutive = 0
			if created {
				result.Created++
				s.countProvision(ctx, "ok")
			}
		}
		if len(page) < statePageSize {
			break
		}
		after = page[len(page)-1]
	}
	if result.Failed > 0 {
		return result, fmt.Errorf("billingaccount: %d customers could not be created", result.Failed)
	}
	s.lastProvision.Store(s.now().Unix())
	return result, nil
}

// provision creates the customer without an earlier reference: the listed
// organization has none at this provider. It reports false for one that is
// awaiting deletion or gone, whose data does not go to the provider.
func (s *Service) provision(ctx context.Context, orgID model.OrgID) (bool, error) {
	org, err := s.deps.Orgs.GetOrganization(ctx, orgID)
	if errors.Is(err, model.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read organization: %w", err)
	}
	if org.Deleted() {
		return false, nil
	}
	ref, err := s.deps.Provider.SyncCustomer(ctx, billing.Customer{
		OrgID: string(org.ID), DisplayName: org.Name, BillingContact: s.billingContact(ctx, org.ID),
	})
	if err != nil {
		return false, fmt.Errorf("sync customer: %w", err)
	}
	if err := s.deps.Store.SetBillingCustomer(ctx, org.ID, ref, s.deps.Provider.Name(), s.now()); err != nil {
		return false, fmt.Errorf("store customer: %w", err)
	}
	return true, nil
}

func (s *Service) countProvision(ctx context.Context, result string) {
	s.provisions.Add(ctx, 1, metric.WithAttributes(attribute.String("result", result)))
}
