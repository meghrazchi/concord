package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func cloneEndpoint(e model.WebhookEndpoint) model.WebhookEndpoint {
	e.Events = slices.Clone(e.Events)
	e.SecretSealed = slices.Clone(e.SecretSealed)
	return e
}

func cloneDelivery(d model.WebhookDelivery) model.WebhookDelivery {
	d.Payload = slices.Clone(d.Payload)
	return d
}

// isJSONObject reports whether b is exactly one JSON object.
func isJSONObject(b []byte) bool {
	t := bytes.TrimSpace(b)
	return len(t) > 0 && t[0] == '{' && json.Valid(t)
}

// endpoint must be called with s.mu held.
func (s *view) endpoint(orgID model.OrgID, id model.WebhookEndpointID) (model.WebhookEndpoint, error) {
	e, ok := s.whEndpoints[id]
	if !ok || e.OrgID != orgID {
		return model.WebhookEndpoint{}, notFound("webhook endpoint")
	}
	return e, nil
}

// begin runs the checks every tenant-scoped call starts with.
func (s *view) begin(ctx context.Context, orgID model.OrgID) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	return s.scope(orgID)
}

// CreateWebhookEndpoint implements ports.WebhookStore.
func (s *view) CreateWebhookEndpoint(ctx context.Context, orgID model.OrgID, endpoint model.WebhookEndpoint) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if err := model.CheckWebhookEndpoint(orgID, &endpoint); err != nil {
		return fmt.Errorf("memory: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(orgID); err != nil {
		return err
	}
	if _, dup := s.whEndpoints[endpoint.ID]; dup {
		return conflict("webhook endpoint id")
	}
	if len(s.orgEndpoints(orgID)) >= ports.MaxWebhookEndpoints {
		return fmt.Errorf("memory: %w", model.TooManyWebhookEndpoints(ports.MaxWebhookEndpoints))
	}
	s.whEndpoints[endpoint.ID] = cloneEndpoint(endpoint)
	return nil
}

// GetWebhookEndpoint implements ports.WebhookStore.
func (s *view) GetWebhookEndpoint(ctx context.Context, orgID model.OrgID, id model.WebhookEndpointID) (model.WebhookEndpoint, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.WebhookEndpoint{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, err := s.endpoint(orgID, id)
	if err != nil {
		return model.WebhookEndpoint{}, err
	}
	return cloneEndpoint(e), nil
}

// orgEndpoints must be called with s.mu held.
func (s *view) orgEndpoints(orgID model.OrgID) []model.WebhookEndpoint {
	var out []model.WebhookEndpoint
	for id := range s.whEndpoints {
		if e := s.whEndpoints[id]; e.OrgID == orgID {
			out = append(out, cloneEndpoint(e))
		}
	}
	return out
}

func endpointKey(e model.WebhookEndpoint) sortKey { return sortKey{e.CreatedAt, string(e.ID)} }

// ListWebhookEndpoints implements ports.WebhookStore.
func (s *view) ListWebhookEndpoints(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.WebhookEndpoint], error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Page[model.WebhookEndpoint]{}, err
	}
	s.mu.RLock()
	items := s.orgEndpoints(orgID)
	s.mu.RUnlock()
	return paginate(items, endpointKey, true, page)
}

// CountWebhookEndpoints implements ports.WebhookStore.
func (s *view) CountWebhookEndpoints(ctx context.Context, orgID model.OrgID) (int, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return 0, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.orgEndpoints(orgID)), nil
}

// ListSubscribedWebhookEndpoints implements ports.WebhookStore.
func (s *view) ListSubscribedWebhookEndpoints(ctx context.Context, orgID model.OrgID, types []model.WebhookEventType) ([]model.WebhookEndpoint, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return nil, err
	}
	s.mu.RLock()
	all := s.orgEndpoints(orgID)
	s.mu.RUnlock()
	out := make([]model.WebhookEndpoint, 0)
	for i := range all {
		if all[i].Active && slices.ContainsFunc(types, all[i].Subscribed) {
			out = append(out, all[i])
		}
	}
	slices.SortFunc(out, func(a, b model.WebhookEndpoint) int { return compareKeys(endpointKey(a), endpointKey(b)) })
	return out[:min(len(out), ports.MaxWebhookEndpoints)], nil
}

// DeleteWebhookEndpoint implements ports.WebhookStore.
func (s *view) DeleteWebhookEndpoint(ctx context.Context, orgID model.OrgID, id model.WebhookEndpointID) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.endpoint(orgID, id); err != nil {
		return err
	}
	delete(s.whEndpoints, id)
	for did := range s.whDeliveries {
		if s.whDeliveries[did].EndpointID == id {
			delete(s.whDeliveries, did)
		}
	}
	return nil
}

// RecordWebhookEndpointHealth implements ports.WebhookStore.
func (s *view) RecordWebhookEndpointHealth(ctx context.Context, orgID model.OrgID, id model.WebhookEndpointID, ok bool, checkedAt time.Time, disableAfter time.Duration, reason string) (model.WebhookEndpoint, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.WebhookEndpoint{}, err
	}
	if disableAfter <= 0 || checkedAt.IsZero() {
		return model.WebhookEndpoint{}, model.Invalid("health", "disable_after must be positive and at set")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	endpoint, err := s.endpoint(orgID, id)
	if err != nil {
		return model.WebhookEndpoint{}, err
	}
	switch {
	case ok:
		endpoint.FailingSince = time.Time{}
	case endpoint.FailingSince.IsZero():
		endpoint.FailingSince = checkedAt
	}
	if !ok && endpoint.Active && checkedAt.Sub(endpoint.FailingSince) >= disableAfter {
		endpoint.Active, endpoint.DisabledReason = false, reason
	}
	s.whEndpoints[id] = endpoint
	return cloneEndpoint(endpoint), nil
}

// EnableWebhookEndpoint implements ports.WebhookStore.
func (s *view) EnableWebhookEndpoint(ctx context.Context, orgID model.OrgID, id model.WebhookEndpointID) (model.WebhookEndpoint, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.WebhookEndpoint{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, err := s.endpoint(orgID, id)
	if err != nil {
		return model.WebhookEndpoint{}, err
	}
	e.Active, e.DisabledReason, e.FailingSince = true, "", time.Time{}
	s.whEndpoints[id] = e
	return cloneEndpoint(e), nil
}

// EnqueueWebhookDeliveries implements ports.WebhookStore.
func (s *view) EnqueueWebhookDeliveries(ctx context.Context, orgID model.OrgID, deliveries []model.WebhookDelivery) error {
	if err := s.begin(ctx, orgID); err != nil {
		return err
	}
	if len(deliveries) > ports.MaxWebhookDeliveriesPerEnqueue {
		return model.Invalid("deliveries", "too many deliveries in one call")
	}
	for i := range deliveries {
		if err := model.CheckWebhookDelivery(orgID, &deliveries[i], isJSONObject); err != nil {
			return fmt.Errorf("memory: %w", err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := make(map[model.WebhookDeliveryID]struct{}, len(deliveries))
	for i := range deliveries {
		if _, err := s.endpoint(orgID, deliveries[i].EndpointID); err != nil {
			return err
		}
		_, dup := s.whDeliveries[deliveries[i].ID]
		_, again := seen[deliveries[i].ID]
		if dup || again {
			return conflict("webhook delivery id")
		}
		seen[deliveries[i].ID] = struct{}{}
	}
	for i := range deliveries {
		d := cloneDelivery(deliveries[i])
		d.Attempts, d.LastHTTPCode = 0, 0
		s.whDeliveries[d.ID] = d
	}
	return nil
}

// GetWebhookDelivery implements ports.WebhookStore.
func (s *view) GetWebhookDelivery(ctx context.Context, orgID model.OrgID, id model.WebhookDeliveryID) (model.WebhookDelivery, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.WebhookDelivery{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.whDeliveries[id]
	if !ok || d.OrgID != orgID {
		return model.WebhookDelivery{}, notFound("webhook delivery")
	}
	return cloneDelivery(d), nil
}

// ListWebhookDeliveries implements ports.WebhookStore.
func (s *view) ListWebhookDeliveries(ctx context.Context, orgID model.OrgID, endpointID model.WebhookEndpointID, page model.PageRequest) (model.Page[model.WebhookDelivery], error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.Page[model.WebhookDelivery]{}, err
	}
	s.mu.RLock()
	if _, err := s.endpoint(orgID, endpointID); err != nil {
		s.mu.RUnlock()
		return model.Page[model.WebhookDelivery]{}, err
	}
	var items []model.WebhookDelivery
	for id := range s.whDeliveries {
		if d := s.whDeliveries[id]; d.OrgID == orgID && d.EndpointID == endpointID {
			items = append(items, cloneDelivery(d))
		}
	}
	s.mu.RUnlock()
	return paginate(items, func(d model.WebhookDelivery) sortKey { return sortKey{d.CreatedAt, string(d.ID)} }, true, page)
}

// ClaimWebhookDeliveries implements ports.WebhookStore.
func (s *view) ClaimWebhookDeliveries(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]model.WebhookDelivery, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if lease <= 0 || limit <= 0 || now.IsZero() {
		return nil, model.Invalid("claim", "lease and limit must be positive and now set")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	due := make([]model.WebhookDelivery, 0)
	for id := range s.whDeliveries {
		d := s.whDeliveries[id]
		if d.Status.Due() && !d.NextRetryAt.After(now) && s.scope(d.OrgID) == nil {
			due = append(due, d)
		}
	}
	slices.SortFunc(due, func(a, b model.WebhookDelivery) int {
		return compareKeys(sortKey{a.NextRetryAt, string(a.ID)}, sortKey{b.NextRetryAt, string(b.ID)})
	})
	claimed := due[:min(limit, len(due))]
	out := make([]model.WebhookDelivery, len(claimed))
	for i := range claimed {
		claimed[i].Attempts++
		claimed[i].NextRetryAt = now.Add(lease)
		s.whDeliveries[claimed[i].ID] = claimed[i]
		out[i] = cloneDelivery(claimed[i])
	}
	return out, nil
}

// CompleteWebhookDelivery implements ports.WebhookStore.
func (s *view) CompleteWebhookDelivery(ctx context.Context, orgID model.OrgID, id model.WebhookDeliveryID, res model.WebhookResult) (model.WebhookDelivery, error) {
	if err := s.begin(ctx, orgID); err != nil {
		return model.WebhookDelivery{}, err
	}
	if err := model.CheckWebhookResult(res); err != nil {
		return model.WebhookDelivery{}, fmt.Errorf("memory: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delivery, ok := s.whDeliveries[id]
	if !ok || delivery.OrgID != orgID {
		return model.WebhookDelivery{}, notFound("webhook delivery")
	}
	if delivery.Attempts != res.Attempt || !delivery.Status.Due() {
		return model.WebhookDelivery{}, notFound("webhook delivery claim")
	}
	delivery.Status, delivery.LastHTTPCode, delivery.NextRetryAt = res.Status, res.HTTPCode, time.Time{}
	if res.Status == model.WebhookRetrying {
		delivery.NextRetryAt = res.NextRetryAt
	}
	s.whDeliveries[id] = delivery
	return cloneDelivery(delivery), nil
}
