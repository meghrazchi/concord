//nolint:wrapcheck // storedb errors are returned to tenantCall or platformCall, which translate them with mapErr; model.Check* errors are domain validation errors.
package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
	"github.com/meghrazchi/concord/internal/core/store/postgres/storedb"
)

func isJSONObject(b []byte) bool {
	t := bytes.TrimSpace(b)
	return len(t) > 0 && t[0] == '{' && json.Valid(t)
}

func endpointKey(orgID model.OrgID, id model.WebhookEndpointID) (org, ep uuid.UUID, err error) {
	if org, err = orgParam(orgID); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if ep, err = fromModel(id.UUID()); err != nil {
		return uuid.Nil, uuid.Nil, notFound("webhook endpoint")
	}
	return org, ep, nil
}

func deliveryKey(orgID model.OrgID, id model.WebhookDeliveryID) (org, d uuid.UUID, err error) {
	if org, err = orgParam(orgID); err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if d, err = fromModel(id.UUID()); err != nil {
		return uuid.Nil, uuid.Nil, notFound("webhook delivery")
	}
	return org, d, nil
}

func toEndpoint(r *storedb.WebhookEndpoint) model.WebhookEndpoint {
	events := make([]model.WebhookEventType, len(r.Events))
	for i, e := range r.Events {
		events[i] = model.WebhookEventType(e)
	}
	return model.WebhookEndpoint{
		ID: model.NewWebhookEndpointID(model.UUID(r.ID)), OrgID: toOrgID(r.OrgID), URL: r.Url, Events: events,
		SecretSealed: r.SigningSecretEnc, Active: r.IsActive, DisabledReason: derefString(r.DisabledReason),
		FailingSince: optionalTime(r.FailingSince), CreatedAt: utc(r.CreatedAt),
	}
}

func toDelivery(r *storedb.WebhookDelivery) model.WebhookDelivery {
	return model.WebhookDelivery{
		ID: model.NewWebhookDeliveryID(model.UUID(r.ID)), OrgID: toOrgID(r.OrgID),
		EndpointID: model.NewWebhookEndpointID(model.UUID(r.EndpointID)), EventID: model.NewEventID(model.UUID(r.EventID)),
		EventType: model.WebhookEventType(r.EventType), Payload: r.PayloadJson, Status: model.WebhookDeliveryStatus(r.Status),
		Attempts: int(r.Attempts), LastHTTPCode: derefCode(r.LastHttpCode), NextRetryAt: optionalTime(r.NextRetryAt),
		CreatedAt: utc(r.CreatedAt),
	}
}

// CreateWebhookEndpoint implements ports.WebhookStore. A per-organization
// advisory lock, held until the transaction ends, makes the count and the
// insert atomic against concurrent creates. A missing organization fails
// the foreign key and is reported as not found.
func (v *view) CreateWebhookEndpoint(ctx context.Context, orgID model.OrgID, endpoint model.WebhookEndpoint) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if err := model.CheckWebhookEndpoint(orgID, &endpoint); err != nil {
		return err
	}
	org, id, err := endpointKey(orgID, endpoint.ID)
	if err != nil {
		return model.Invalid("id", "malformed endpoint id")
	}
	events := make([]string, len(endpoint.Events))
	for i, t := range endpoint.Events {
		events[i] = string(t)
	}
	return v.tenantCall(ctx, "create webhook endpoint", orgID, true, func(queries *storedb.Queries) error {
		if err := queries.LockOrgWebhookEndpoints(ctx, "concord.webhook_endpoints:"+org.String()); err != nil {
			return fmt.Errorf("lock: %w", err)
		}
		n, err := queries.CountWebhookEndpoints(ctx, org)
		if err != nil {
			return fmt.Errorf("count: %w", err)
		}
		if n >= ports.MaxWebhookEndpoints {
			return model.TooManyWebhookEndpoints(ports.MaxWebhookEndpoints)
		}
		return queries.CreateWebhookEndpoint(ctx, storedb.CreateWebhookEndpointParams{
			ID: id, OrgID: org, Url: endpoint.URL, Events: events, SigningSecretEnc: endpoint.SecretSealed, IsActive: endpoint.Active,
			DisabledReason: nullString(endpoint.DisabledReason), FailingSince: nullTime(endpoint.FailingSince), CreatedAt: endpoint.CreatedAt,
		})
	})
}

// GetWebhookEndpoint implements ports.WebhookStore.
func (v *view) GetWebhookEndpoint(ctx context.Context, orgID model.OrgID, id model.WebhookEndpointID) (model.WebhookEndpoint, error) {
	org, ep, err := endpointKey(orgID, id)
	if err != nil {
		return model.WebhookEndpoint{}, err
	}
	var row storedb.WebhookEndpoint
	err = v.tenantCall(ctx, "get webhook endpoint", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetWebhookEndpoint(ctx, storedb.GetWebhookEndpointParams{OrgID: org, ID: ep})
		return err
	})
	if err != nil {
		return model.WebhookEndpoint{}, err
	}
	return toEndpoint(&row), nil
}

// ListWebhookEndpoints implements ports.WebhookStore.
func (v *view) ListWebhookEndpoints(ctx context.Context, orgID model.OrgID, page model.PageRequest) (model.Page[model.WebhookEndpoint], error) {
	org, err := orgParam(orgID)
	if err != nil {
		return model.Page[model.WebhookEndpoint]{}, err
	}
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.WebhookEndpoint]{}, err
	}
	var rows []storedb.WebhookEndpoint
	err = v.tenantCall(ctx, "list webhook endpoints", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListWebhookEndpoints(ctx, storedb.ListWebhookEndpointsParams{
			OrgID: org, BeforeCreatedAt: start.at, BeforeID: start.id, RowLimit: pageLimit(page),
		})
		return err
	})
	if err != nil {
		return model.Page[model.WebhookEndpoint]{}, err
	}
	return finishPage(rows, page,
		func(r storedb.WebhookEndpoint) cursor { return cursor{r.CreatedAt, r.ID} },
		func(r storedb.WebhookEndpoint) model.WebhookEndpoint { return toEndpoint(&r) }), nil
}

// CountWebhookEndpoints implements ports.WebhookStore.
func (v *view) CountWebhookEndpoints(ctx context.Context, orgID model.OrgID) (int, error) {
	org, err := orgParam(orgID)
	if err != nil {
		return 0, err
	}
	var n int64
	err = v.tenantCall(ctx, "count webhook endpoints", orgID, false, func(q *storedb.Queries) error {
		n, err = q.CountWebhookEndpoints(ctx, org)
		return err
	})
	return int(n), err
}

// ListSubscribedWebhookEndpoints implements ports.WebhookStore.
func (v *view) ListSubscribedWebhookEndpoints(ctx context.Context, orgID model.OrgID, types []model.WebhookEventType) ([]model.WebhookEndpoint, error) {
	org, err := orgParam(orgID)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(types))
	for i, t := range types {
		names[i] = string(t)
	}
	var rows []storedb.WebhookEndpoint
	err = v.tenantCall(ctx, "list subscribed webhook endpoints", orgID, false, func(q *storedb.Queries) error {
		rows, err = q.ListSubscribedWebhookEndpoints(ctx, storedb.ListSubscribedWebhookEndpointsParams{
			OrgID: org, Types: names, RowLimit: ports.MaxWebhookEndpoints,
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.WebhookEndpoint, len(rows))
	for i := range rows {
		out[i] = toEndpoint(&rows[i])
	}
	return out, nil
}

// DeleteWebhookEndpoint implements ports.WebhookStore (deliveries cascade).
func (v *view) DeleteWebhookEndpoint(ctx context.Context, orgID model.OrgID, id model.WebhookEndpointID) error {
	org, ep, err := endpointKey(orgID, id)
	if err != nil {
		return err
	}
	return v.tenantCall(ctx, "delete webhook endpoint", orgID, true, func(q *storedb.Queries) error {
		n, err := q.DeleteWebhookEndpoint(ctx, storedb.DeleteWebhookEndpointParams{OrgID: org, ID: ep})
		if err == nil && n == 0 {
			return notFound("webhook endpoint")
		}
		return err
	})
}

// RecordWebhookEndpointHealth implements ports.WebhookStore in one
// statement, so concurrent attempts cannot lose an update.
func (v *view) RecordWebhookEndpointHealth(ctx context.Context, orgID model.OrgID, id model.WebhookEndpointID, ok bool, checkedAt time.Time, disableAfter time.Duration, reason string) (model.WebhookEndpoint, error) {
	if disableAfter <= 0 || checkedAt.IsZero() {
		return model.WebhookEndpoint{}, model.Invalid("health", "disable_after must be positive and at set")
	}
	org, ep, err := endpointKey(orgID, id)
	if err != nil {
		return model.WebhookEndpoint{}, err
	}
	var row storedb.WebhookEndpoint
	err = v.tenantCall(ctx, "record webhook endpoint health", orgID, true, func(q *storedb.Queries) error {
		row, err = q.RecordWebhookEndpointHealth(ctx, storedb.RecordWebhookEndpointHealthParams{
			Reason: reason, OrgID: org, Ok: ok, At: checkedAt, ID: ep,
			DisableAfter: pgtype.Interval{Microseconds: disableAfter.Microseconds(), Valid: true},
		})
		return err
	})
	if err != nil {
		return model.WebhookEndpoint{}, err
	}
	return toEndpoint(&row), nil
}

// EnableWebhookEndpoint implements ports.WebhookStore.
func (v *view) EnableWebhookEndpoint(ctx context.Context, orgID model.OrgID, id model.WebhookEndpointID) (model.WebhookEndpoint, error) {
	org, ep, err := endpointKey(orgID, id)
	if err != nil {
		return model.WebhookEndpoint{}, err
	}
	var row storedb.WebhookEndpoint
	err = v.tenantCall(ctx, "enable webhook endpoint", orgID, true, func(q *storedb.Queries) error {
		row, err = q.EnableWebhookEndpoint(ctx, storedb.EnableWebhookEndpointParams{OrgID: org, ID: ep})
		return err
	})
	if err != nil {
		return model.WebhookEndpoint{}, err
	}
	return toEndpoint(&row), nil
}

// EnqueueWebhookDeliveries implements ports.WebhookStore: every endpoint is
// checked in orgID, then one batch inserts every row (atomic behind the
// call's transaction or savepoint).
func (v *view) EnqueueWebhookDeliveries(ctx context.Context, orgID model.OrgID, deliveries []model.WebhookDelivery) error {
	if err := v.scope(orgID); err != nil {
		return err
	}
	if len(deliveries) > ports.MaxWebhookDeliveriesPerEnqueue {
		return model.Invalid("deliveries", fmt.Sprintf("at most %d deliveries per call", ports.MaxWebhookDeliveriesPerEnqueue))
	}
	if len(deliveries) == 0 {
		return v.live(ctx)
	}
	org, err := orgParam(orgID)
	if err != nil {
		return err
	}
	params := make([]storedb.InsertWebhookDeliveryParams, len(deliveries))
	seen := map[uuid.UUID]struct{}{}
	endpoints := make([]uuid.UUID, 0, 1)
	for i := range deliveries {
		delivery := &deliveries[i]
		if err := model.CheckWebhookDelivery(orgID, delivery, isJSONObject); err != nil {
			return err
		}
		id, err := fromModel(delivery.ID.UUID())
		if err != nil {
			return model.Invalid("id", "malformed delivery id")
		}
		eventUUID, err := fromModel(delivery.EventID.UUID())
		if err != nil {
			return model.Invalid("event_id", "malformed event id")
		}
		endpointUUID, err := fromModel(delivery.EndpointID.UUID())
		if err != nil {
			return notFound("webhook endpoint")
		}
		if _, ok := seen[endpointUUID]; !ok {
			seen[endpointUUID] = struct{}{}
			endpoints = append(endpoints, endpointUUID)
		}
		params[i] = storedb.InsertWebhookDeliveryParams{
			ID: id, OrgID: org, EndpointID: endpointUUID, EventID: eventUUID, EventType: string(delivery.EventType),
			PayloadJson: delivery.Payload, NextRetryAt: nullTime(delivery.NextRetryAt), CreatedAt: delivery.CreatedAt,
		}
	}
	return v.tenantCall(ctx, "enqueue webhook deliveries", orgID, true, func(q *storedb.Queries) error {
		n, err := q.CountWebhookEndpointsByID(ctx, storedb.CountWebhookEndpointsByIDParams{OrgID: org, Ids: endpoints})
		if err != nil {
			return fmt.Errorf("count endpoints: %w", err)
		}
		if n != int64(len(endpoints)) {
			return notFound("webhook endpoint")
		}
		return execBatch(q.InsertWebhookDelivery(ctx, params))
	})
}

// GetWebhookDelivery implements ports.WebhookStore.
func (v *view) GetWebhookDelivery(ctx context.Context, orgID model.OrgID, id model.WebhookDeliveryID) (model.WebhookDelivery, error) {
	org, d, err := deliveryKey(orgID, id)
	if err != nil {
		return model.WebhookDelivery{}, err
	}
	var row storedb.WebhookDelivery
	err = v.tenantCall(ctx, "get webhook delivery", orgID, false, func(q *storedb.Queries) error {
		row, err = q.GetWebhookDelivery(ctx, storedb.GetWebhookDeliveryParams{OrgID: org, ID: d})
		return err
	})
	if err != nil {
		return model.WebhookDelivery{}, err
	}
	return toDelivery(&row), nil
}

// ListWebhookDeliveries implements ports.WebhookStore.
func (v *view) ListWebhookDeliveries(ctx context.Context, orgID model.OrgID, endpointID model.WebhookEndpointID, page model.PageRequest) (model.Page[model.WebhookDelivery], error) {
	org, endpointUUID, err := endpointKey(orgID, endpointID)
	if err != nil {
		return model.Page[model.WebhookDelivery]{}, err
	}
	start, err := pageStart(page, true)
	if err != nil {
		return model.Page[model.WebhookDelivery]{}, err
	}
	var rows []storedb.WebhookDelivery
	err = v.tenantCall(ctx, "list webhook deliveries", orgID, false, func(q *storedb.Queries) error {
		n, err := q.CountWebhookEndpointsByID(ctx, storedb.CountWebhookEndpointsByIDParams{OrgID: org, Ids: []uuid.UUID{endpointUUID}})
		if err != nil {
			return fmt.Errorf("endpoint exists: %w", err)
		}
		if n == 0 {
			return notFound("webhook endpoint")
		}
		rows, err = q.ListWebhookDeliveries(ctx, storedb.ListWebhookDeliveriesParams{
			OrgID: org, EndpointID: endpointUUID, BeforeCreatedAt: start.at, BeforeID: start.id, RowLimit: pageLimit(page),
		})
		return err
	})
	if err != nil {
		return model.Page[model.WebhookDelivery]{}, err
	}
	return finishPage(rows, page,
		func(r storedb.WebhookDelivery) cursor { return cursor{r.CreatedAt, r.ID} },
		func(r storedb.WebhookDelivery) model.WebhookDelivery { return toDelivery(&r) }), nil
}

// ClaimWebhookDeliveries implements ports.WebhookStore through the SECURITY
// DEFINER concord_claim_webhook_deliveries (FOR UPDATE SKIP LOCKED:
// concurrent dispatchers never claim the same delivery).
func (v *view) ClaimWebhookDeliveries(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]model.WebhookDelivery, error) {
	if lease <= 0 || limit <= 0 {
		return nil, model.Invalid("claim", "lease and limit must be positive")
	}
	if err := requireTime("now", now); err != nil {
		return nil, err
	}
	var rows []storedb.WebhookDelivery
	err := v.platformCall(ctx, "claim webhook deliveries", true, func(q *storedb.Queries) error {
		var err error
		rows, err = q.ClaimWebhookDeliveries(ctx, storedb.ClaimWebhookDeliveriesParams{
			ClaimedAt: now, LeaseUntil: now.Add(lease), RowLimit: int64(min(limit, maxClaim)),
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]model.WebhookDelivery, len(rows))
	for i := range rows {
		out[i] = toDelivery(&rows[i])
	}
	return out, nil
}

// CompleteWebhookDelivery implements ports.WebhookStore; a lost claim
// matches no row and is reported as not found.
func (v *view) CompleteWebhookDelivery(ctx context.Context, orgID model.OrgID, id model.WebhookDeliveryID, res model.WebhookResult) (model.WebhookDelivery, error) {
	if err := model.CheckWebhookResult(res); err != nil {
		return model.WebhookDelivery{}, err
	}
	org, deliveryUUID, err := deliveryKey(orgID, id)
	if err != nil {
		return model.WebhookDelivery{}, err
	}
	var next *time.Time
	if res.Status == model.WebhookRetrying {
		next = &res.NextRetryAt
	}
	var row storedb.WebhookDelivery
	err = v.tenantCall(ctx, "complete webhook delivery", orgID, true, func(q *storedb.Queries) error {
		row, err = q.CompleteWebhookDelivery(ctx, storedb.CompleteWebhookDeliveryParams{
			Status: string(res.Status), LastHttpCode: nullCode(res.HTTPCode), NextRetryAt: next, OrgID: org, ID: deliveryUUID,
			Attempts: int64(res.Attempt),
		})
		return err
	})
	if err != nil {
		return model.WebhookDelivery{}, err
	}
	return toDelivery(&row), nil
}
