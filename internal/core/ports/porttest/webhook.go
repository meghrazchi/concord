package porttest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

func newEndpoint(t *testing.T, orgID model.OrgID, n int, events ...model.WebhookEventType) model.WebhookEndpoint {
	t.Helper()
	if len(events) == 0 {
		events = []model.WebhookEventType{model.WebhookEmailDelivered, model.WebhookEmailBounced}
	}
	return model.WebhookEndpoint{
		ID: model.NewWebhookEndpointID(newUUID(t)), OrgID: orgID, URL: "https://hooks.example.com/" + unique("h"),
		Events: events, SecretSealed: []byte("sealed-secret"), Active: true, CreatedAt: at(n),
	}
}

func storedEndpoint(ctx context.Context, t *testing.T, s ports.Stores, orgID model.OrgID, n int, events ...model.WebhookEventType) model.WebhookEndpoint {
	t.Helper()
	e := newEndpoint(t, orgID, n, events...)
	require.NoError(t, s.Webhooks.CreateWebhookEndpoint(ctx, orgID, e))
	return e
}

func newDelivery(t *testing.T, e *model.WebhookEndpoint, n int) model.WebhookDelivery {
	t.Helper()
	return model.WebhookDelivery{
		ID: model.NewWebhookDeliveryID(newUUID(t)), OrgID: e.OrgID, EndpointID: e.ID,
		EventID: model.NewEventID(newUUID(t)), EventType: model.WebhookEmailDelivered,
		Payload: []byte(`{"type":"email.delivered","data":{"n":1}}`), Status: model.WebhookPending,
		CreatedAt: at(n), NextRetryAt: at(n),
	}
}

// newestID returns the ID of orgID's newest endpoint.
func newestID(t *testing.T, s ports.Stores, orgID model.OrgID) model.WebhookEndpointID {
	t.Helper()
	page, err := s.Webhooks.ListWebhookEndpoints(t.Context(), orgID, model.PageRequest{Size: 1})
	require.NoError(t, err)
	require.NotEmpty(t, page.Items)
	return page.Items[0].ID
}

func jsonEqual(t *testing.T, want, got []byte) {
	t.Helper()
	var w, g any
	require.NoError(t, json.Unmarshal(want, &w))
	require.NoError(t, json.Unmarshal(got, &g))
	assert.Equal(t, w, g)
}

// RunWebhookStoreSuite checks ports.WebhookStore.
func RunWebhookStoreSuite(t *testing.T, newStores Factory) {
	t.Helper()
	t.Run("endpoints", func(t *testing.T) { webhookEndpointCases(t, newStores) })
	t.Run("health", func(t *testing.T) { webhookHealthCases(t, newStores) })
	t.Run("deliveries", func(t *testing.T) { webhookDeliveryCases(t, newStores) })
	t.Run("claim", func(t *testing.T) { webhookClaimCases(t, newStores) })
}

func webhookEndpointCases(t *testing.T, newStores Factory) {
	t.Helper()
	t.Run("create, get, list, count, delete", func(t *testing.T) {
		s := newStores(t)
		a, b := newOrg(t, s), newOrg(t, s)
		ctx := t.Context()
		e1 := storedEndpoint(ctx, t, s, a.ID, 1)
		e2 := storedEndpoint(ctx, t, s, a.ID, 2, model.WebhookEmailQueued)
		storedEndpoint(ctx, t, s, b.ID, 3)

		got, err := s.Webhooks.GetWebhookEndpoint(ctx, a.ID, e1.ID)
		require.NoError(t, err)
		assert.Equal(t, e1.URL, got.URL)
		assert.Equal(t, e1.Events, got.Events)
		assert.Equal(t, e1.SecretSealed, got.SecretSealed)
		assert.True(t, got.Active)
		assert.Empty(t, got.DisabledReason)
		assert.True(t, got.FailingSince.IsZero())
		sameTime(t, e1.CreatedAt, got.CreatedAt)

		_, err = s.Webhooks.GetWebhookEndpoint(ctx, b.ID, e1.ID)
		require.ErrorIs(t, err, model.ErrNotFound, "org B cannot read org A's endpoint")

		all := collect(t, 1, func(p model.PageRequest) (model.Page[model.WebhookEndpoint], error) {
			return s.Webhooks.ListWebhookEndpoints(ctx, a.ID, p)
		})
		require.Len(t, all, 2)
		assert.Equal(t, e2.ID, all[0].ID, "newest first")
		n, err := s.Webhooks.CountWebhookEndpoints(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, 2, n)

		require.ErrorIs(t, s.Webhooks.DeleteWebhookEndpoint(ctx, b.ID, e1.ID), model.ErrNotFound)
		require.NoError(t, s.Webhooks.DeleteWebhookEndpoint(ctx, a.ID, e1.ID))
		require.ErrorIs(t, s.Webhooks.DeleteWebhookEndpoint(ctx, a.ID, e1.ID), model.ErrNotFound)
		n, err = s.Webhooks.CountWebhookEndpoints(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, 1, n)
	})

	t.Run("create validation", func(t *testing.T) {
		s := newStores(t)
		a, b := newOrg(t, s), newOrg(t, s)
		ctx := t.Context()
		checkTenantArgument(t, a.ID, b.ID, func(tenant model.OrgID) error {
			return s.Webhooks.CreateWebhookEndpoint(ctx, tenant, newEndpoint(t, a.ID, 1))
		})
		e := newEndpoint(t, a.ID, 1)
		require.NoError(t, s.Webhooks.CreateWebhookEndpoint(ctx, a.ID, e))
		require.ErrorIs(t, s.Webhooks.CreateWebhookEndpoint(ctx, a.ID, e), model.ErrConflict)
		missing := missingOrg(t)
		require.ErrorIs(t, s.Webhooks.CreateWebhookEndpoint(ctx, missing, newEndpoint(t, missing, 1)), model.ErrNotFound)
		for name, mutate := range map[string]func(*model.WebhookEndpoint){
			"no id":         func(e *model.WebhookEndpoint) { e.ID = "" },
			"no url":        func(e *model.WebhookEndpoint) { e.URL = "" },
			"no events":     func(e *model.WebhookEndpoint) { e.Events = nil },
			"unknown event": func(e *model.WebhookEndpoint) { e.Events = []model.WebhookEventType{"email.nope"} },
			"duplicate":     func(e *model.WebhookEndpoint) { e.Events = []model.WebhookEventType{"email.sent", "email.sent"} },
			"no secret":     func(e *model.WebhookEndpoint) { e.SecretSealed = nil },
			"no created_at": func(e *model.WebhookEndpoint) { e.CreatedAt = time.Time{} },
		} {
			bad := newEndpoint(t, a.ID, 1)
			mutate(&bad)
			require.ErrorIs(t, s.Webhooks.CreateWebhookEndpoint(ctx, a.ID, bad), model.ErrInvalid, name)
		}
	})

	t.Run("endpoint limit, also under concurrent creates", func(t *testing.T) {
		s := newStores(t)
		a, b := newOrg(t, s), newOrg(t, s)
		ctx := t.Context()
		for i := range ports.MaxWebhookEndpoints - 2 {
			storedEndpoint(ctx, t, s, a.ID, i)
		}
		errs := race(6, func(i int) error {
			return s.Webhooks.CreateWebhookEndpoint(ctx, a.ID, newEndpoint(t, a.ID, 100+i))
		})
		created := 0
		for _, err := range errs {
			if err == nil {
				created++
				continue
			}
			require.ErrorIs(t, err, model.ErrInvalid, "only the limit refuses a create")
		}
		assert.Equal(t, 2, created, "concurrent creates stop exactly at the limit")
		n, err := s.Webhooks.CountWebhookEndpoints(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, ports.MaxWebhookEndpoints, n)
		require.ErrorIs(t, s.Webhooks.CreateWebhookEndpoint(ctx, a.ID, newEndpoint(t, a.ID, 200)), model.ErrInvalid)
		storedEndpoint(ctx, t, s, b.ID, 1) // the limit is per organization
		require.NoError(t, s.Webhooks.DeleteWebhookEndpoint(ctx, a.ID, newestID(t, s, a.ID)))
		storedEndpoint(ctx, t, s, a.ID, 300) // a delete frees a slot
	})

	t.Run("subscribed endpoints", func(t *testing.T) {
		s := newStores(t)
		a, b := newOrg(t, s), newOrg(t, s)
		ctx := t.Context()
		e1 := storedEndpoint(ctx, t, s, a.ID, 2, model.WebhookEmailDelivered)
		e2 := storedEndpoint(ctx, t, s, a.ID, 1, model.WebhookEmailBounced, model.WebhookEmailDelivered)
		storedEndpoint(ctx, t, s, a.ID, 3, model.WebhookEmailQueued)
		storedEndpoint(ctx, t, s, b.ID, 1, model.WebhookEmailDelivered)
		off := storedEndpoint(ctx, t, s, a.ID, 4, model.WebhookEmailDelivered)
		_, err := s.Webhooks.RecordWebhookEndpointHealth(ctx, a.ID, off.ID, false, at(10), time.Second, "failing")
		require.NoError(t, err)
		_, err = s.Webhooks.RecordWebhookEndpointHealth(ctx, a.ID, off.ID, false, at(11), time.Second, "failing")
		require.NoError(t, err)

		got, err := s.Webhooks.ListSubscribedWebhookEndpoints(ctx, a.ID, []model.WebhookEventType{model.WebhookEmailDelivered})
		require.NoError(t, err)
		require.Len(t, got, 2, "inactive, unsubscribed and other tenants' endpoints are excluded")
		assert.Equal(t, e2.ID, got[0].ID, "oldest first")
		assert.Equal(t, e1.ID, got[1].ID)
		got, err = s.Webhooks.ListSubscribedWebhookEndpoints(ctx, a.ID, []model.WebhookEventType{model.WebhookEmailBounced, model.WebhookEmailQueued})
		require.NoError(t, err)
		assert.Len(t, got, 2)
		got, err = s.Webhooks.ListSubscribedWebhookEndpoints(ctx, a.ID, nil)
		require.NoError(t, err)
		assert.Empty(t, got)
	})
}

func webhookHealthCases(t *testing.T, newStores Factory) {
	t.Helper()
	t.Run("failing, recovering and disabling", func(t *testing.T) {
		s := newStores(t)
		a, b := newOrg(t, s), newOrg(t, s)
		ctx := t.Context()
		e := storedEndpoint(ctx, t, s, a.ID, 1)
		const window = time.Hour

		got, err := s.Webhooks.RecordWebhookEndpointHealth(ctx, a.ID, e.ID, false, at(10), window, "failing")
		require.NoError(t, err)
		sameTime(t, at(10), got.FailingSince)
		assert.True(t, got.Active)
		got, err = s.Webhooks.RecordWebhookEndpointHealth(ctx, a.ID, e.ID, false, at(20), window, "failing")
		require.NoError(t, err)
		sameTime(t, at(10), got.FailingSince, "the run keeps its start")
		got, err = s.Webhooks.RecordWebhookEndpointHealth(ctx, a.ID, e.ID, true, at(30), window, "failing")
		require.NoError(t, err)
		assert.True(t, got.FailingSince.IsZero(), "success clears the run")

		_, err = s.Webhooks.RecordWebhookEndpointHealth(ctx, a.ID, e.ID, false, at(100), window, "failing")
		require.NoError(t, err)
		got, err = s.Webhooks.RecordWebhookEndpointHealth(ctx, a.ID, e.ID, false, at(100).Add(window), window, "failing for 72h")
		require.NoError(t, err)
		assert.False(t, got.Active, "disabled after the window")
		assert.Equal(t, "failing for 72h", got.DisabledReason)
		got, err = s.Webhooks.RecordWebhookEndpointHealth(ctx, a.ID, e.ID, true, at(9999), window, "x")
		require.NoError(t, err)
		assert.False(t, got.Active, "a disabled endpoint stays disabled")
		stored, err := s.Webhooks.GetWebhookEndpoint(ctx, a.ID, e.ID)
		require.NoError(t, err)
		assert.False(t, stored.Active)

		_, err = s.Webhooks.EnableWebhookEndpoint(ctx, b.ID, e.ID)
		require.ErrorIs(t, err, model.ErrNotFound, "org B cannot enable org A's endpoint")
		got, err = s.Webhooks.EnableWebhookEndpoint(ctx, a.ID, e.ID)
		require.NoError(t, err)
		assert.True(t, got.Active, "enabled again")
		assert.Empty(t, got.DisabledReason)
		assert.True(t, got.FailingSince.IsZero(), "the failure run starts over")
		got, err = s.Webhooks.RecordWebhookEndpointHealth(ctx, a.ID, e.ID, false, at(20000), window, "failing")
		require.NoError(t, err)
		assert.True(t, got.Active, "one failure after enabling does not disable it again")
		sameTime(t, at(20000), got.FailingSince)
		_, err = s.Webhooks.EnableWebhookEndpoint(ctx, a.ID, model.NewWebhookEndpointID(newUUID(t)))
		require.ErrorIs(t, err, model.ErrNotFound)

		_, err = s.Webhooks.RecordWebhookEndpointHealth(ctx, b.ID, e.ID, false, at(1), window, "x")
		require.ErrorIs(t, err, model.ErrNotFound)
		_, err = s.Webhooks.RecordWebhookEndpointHealth(ctx, a.ID, e.ID, false, at(1), 0, "x")
		require.ErrorIs(t, err, model.ErrInvalid)
		_, err = s.Webhooks.RecordWebhookEndpointHealth(ctx, a.ID, e.ID, false, time.Time{}, window, "x")
		require.ErrorIs(t, err, model.ErrInvalid)
	})
}

func webhookDeliveryCases(t *testing.T, newStores Factory) {
	t.Helper()
	t.Run("enqueue, get, list, complete", func(t *testing.T) {
		s := newStores(t)
		a, b := newOrg(t, s), newOrg(t, s)
		ctx := t.Context()
		e := storedEndpoint(ctx, t, s, a.ID, 1)
		other := storedEndpoint(ctx, t, s, a.ID, 1)
		d1, d2, d3 := newDelivery(t, &e, 1), newDelivery(t, &e, 2), newDelivery(t, &other, 3)
		require.NoError(t, s.Webhooks.EnqueueWebhookDeliveries(ctx, a.ID, []model.WebhookDelivery{d1, d2, d3}))

		got, err := s.Webhooks.GetWebhookDelivery(ctx, a.ID, d1.ID)
		require.NoError(t, err)
		assert.Equal(t, d1.EndpointID, got.EndpointID)
		assert.Equal(t, d1.EventID, got.EventID)
		assert.Equal(t, d1.EventType, got.EventType)
		jsonEqual(t, d1.Payload, got.Payload)
		assert.Equal(t, model.WebhookPending, got.Status)
		assert.Zero(t, got.Attempts)
		assert.Zero(t, got.LastHTTPCode)
		sameTime(t, d1.CreatedAt, got.CreatedAt)
		sameTime(t, d1.NextRetryAt, got.NextRetryAt)
		_, err = s.Webhooks.GetWebhookDelivery(ctx, b.ID, d1.ID)
		require.ErrorIs(t, err, model.ErrNotFound)

		list := collect(t, 1, func(p model.PageRequest) (model.Page[model.WebhookDelivery], error) {
			return s.Webhooks.ListWebhookDeliveries(ctx, a.ID, e.ID, p)
		})
		require.Len(t, list, 2, "only the endpoint's deliveries")
		assert.Equal(t, d2.ID, list[0].ID, "newest first")
		_, err = s.Webhooks.ListWebhookDeliveries(ctx, b.ID, e.ID, model.PageRequest{})
		require.ErrorIs(t, err, model.ErrNotFound)

		claimed, err := s.Webhooks.ClaimWebhookDeliveries(ctx, at(1), time.Minute, 1)
		require.NoError(t, err)
		require.Len(t, claimed, 1)
		require.Equal(t, d1.ID, claimed[0].ID)
		done, err := s.Webhooks.CompleteWebhookDelivery(ctx, a.ID, d1.ID, model.WebhookResult{Status: model.WebhookRetrying, HTTPCode: 503, NextRetryAt: at(60), Attempt: 1})
		require.NoError(t, err)
		assert.Equal(t, model.WebhookRetrying, done.Status)
		assert.Equal(t, 503, done.LastHTTPCode)
		sameTime(t, at(60), done.NextRetryAt)
		done, err = s.Webhooks.CompleteWebhookDelivery(ctx, a.ID, d1.ID, model.WebhookResult{Status: model.WebhookDelivered, HTTPCode: 204, NextRetryAt: at(99), Attempt: 1})
		require.NoError(t, err)
		assert.Equal(t, model.WebhookDelivered, done.Status)
		assert.True(t, done.NextRetryAt.IsZero(), "no retry once delivered")
		_, err = s.Webhooks.CompleteWebhookDelivery(ctx, a.ID, d1.ID, model.WebhookResult{Status: model.WebhookRetrying, NextRetryAt: at(99), Attempt: 1})
		require.ErrorIs(t, err, model.ErrNotFound, "a completed delivery is not completed again")
		_, err = s.Webhooks.CompleteWebhookDelivery(ctx, b.ID, d1.ID, model.WebhookResult{Status: model.WebhookDLQ, Attempt: 1})
		require.ErrorIs(t, err, model.ErrNotFound)
		for _, bad := range []model.WebhookResult{{Status: model.WebhookPending, Attempt: 1}, {Status: "x", Attempt: 1}, {Status: model.WebhookRetrying, Attempt: 1}, {Status: model.WebhookDLQ}} {
			_, err = s.Webhooks.CompleteWebhookDelivery(ctx, a.ID, d2.ID, bad)
			require.ErrorIs(t, err, model.ErrInvalid)
		}

		require.NoError(t, s.Webhooks.DeleteWebhookEndpoint(ctx, a.ID, e.ID))
		_, err = s.Webhooks.GetWebhookDelivery(ctx, a.ID, d2.ID)
		require.ErrorIs(t, err, model.ErrNotFound, "deleting an endpoint deletes its deliveries")
	})

	t.Run("enqueue validation and atomicity", func(t *testing.T) {
		s := newStores(t)
		a, b := newOrg(t, s), newOrg(t, s)
		ctx := t.Context()
		e := storedEndpoint(ctx, t, s, a.ID, 1)
		eb := storedEndpoint(ctx, t, s, b.ID, 1)
		checkTenantArgument(t, a.ID, b.ID, func(tenant model.OrgID) error {
			return s.Webhooks.EnqueueWebhookDeliveries(ctx, tenant, []model.WebhookDelivery{newDelivery(t, &e, 1)})
		})
		good := newDelivery(t, &e, 2)
		foreign := newDelivery(t, &eb, 2)
		foreign.OrgID = a.ID
		require.ErrorIs(t, s.Webhooks.EnqueueWebhookDeliveries(ctx, a.ID, []model.WebhookDelivery{good, foreign}), model.ErrNotFound,
			"an endpoint of another organization is not found")
		_, err := s.Webhooks.GetWebhookDelivery(ctx, a.ID, good.ID)
		require.ErrorIs(t, err, model.ErrNotFound, "nothing is stored when one entry fails")
		require.NoError(t, s.Webhooks.EnqueueWebhookDeliveries(ctx, a.ID, []model.WebhookDelivery{good}))
		require.ErrorIs(t, s.Webhooks.EnqueueWebhookDeliveries(ctx, a.ID, []model.WebhookDelivery{good}), model.ErrConflict)
		require.NoError(t, s.Webhooks.EnqueueWebhookDeliveries(ctx, a.ID, nil))
		for name, mutate := range map[string]func(*model.WebhookDelivery){
			"no id":       func(d *model.WebhookDelivery) { d.ID = "" },
			"no event id": func(d *model.WebhookDelivery) { d.EventID = "" },
			"bad type":    func(d *model.WebhookDelivery) { d.EventType = "x" },
			"not pending": func(d *model.WebhookDelivery) { d.Status = model.WebhookDelivered },
			"array":       func(d *model.WebhookDelivery) { d.Payload = []byte(`[1]`) },
			"not json":    func(d *model.WebhookDelivery) { d.Payload = []byte(`{`) },
			"no created":  func(d *model.WebhookDelivery) { d.CreatedAt = time.Time{} },
			"no due":      func(d *model.WebhookDelivery) { d.NextRetryAt = time.Time{} },
		} {
			bad := newDelivery(t, &e, 1)
			mutate(&bad)
			require.ErrorIs(t, s.Webhooks.EnqueueWebhookDeliveries(ctx, a.ID, []model.WebhookDelivery{bad}), model.ErrInvalid, name)
		}
		many := make([]model.WebhookDelivery, ports.MaxWebhookDeliveriesPerEnqueue+1)
		for i := range many {
			many[i] = newDelivery(t, &e, 1)
		}
		require.ErrorIs(t, s.Webhooks.EnqueueWebhookDeliveries(ctx, a.ID, many), model.ErrInvalid)
	})
}

func webhookClaimCases(t *testing.T, newStores Factory) {
	t.Helper()
	const lease = time.Minute
	t.Run("claim leases due deliveries across tenants", func(t *testing.T) {
		s := newStores(t)
		a, b := newOrg(t, s), newOrg(t, s)
		ctx := t.Context()
		ea, eb := storedEndpoint(ctx, t, s, a.ID, 1), storedEndpoint(ctx, t, s, b.ID, 1)
		da, db := newDelivery(t, &ea, 1), newDelivery(t, &eb, 2)
		later := newDelivery(t, &ea, 500)
		require.NoError(t, s.Webhooks.EnqueueWebhookDeliveries(ctx, a.ID, []model.WebhookDelivery{da, later}))
		require.NoError(t, s.Webhooks.EnqueueWebhookDeliveries(ctx, b.ID, []model.WebhookDelivery{db}))

		claimed, err := s.Webhooks.ClaimWebhookDeliveries(ctx, at(10), lease, 10)
		require.NoError(t, err)
		require.Len(t, claimed, 2, "spans organizations; not-yet-due rows wait")
		assert.Equal(t, da.ID, claimed[0].ID, "earliest due first")
		assert.Equal(t, a.ID, claimed[0].OrgID)
		assert.Equal(t, 1, claimed[0].Attempts)
		sameTime(t, at(10).Add(lease), claimed[0].NextRetryAt)
		jsonEqual(t, da.Payload, claimed[0].Payload)
		assert.Equal(t, db.ID, claimed[1].ID)

		claimed, err = s.Webhooks.ClaimWebhookDeliveries(ctx, at(10).Add(lease-time.Second), lease, 10)
		require.NoError(t, err)
		assert.Empty(t, claimed, "leased deliveries are not claimed again")

		_, err = s.Webhooks.CompleteWebhookDelivery(ctx, a.ID, da.ID, model.WebhookResult{Status: model.WebhookDelivered, HTTPCode: 200, Attempt: 1})
		require.NoError(t, err)
		_, err = s.Webhooks.CompleteWebhookDelivery(ctx, b.ID, db.ID, model.WebhookResult{Status: model.WebhookDLQ, HTTPCode: 500, Attempt: 1})
		require.NoError(t, err)
		claimed, err = s.Webhooks.ClaimWebhookDeliveries(ctx, at(10000), lease, 10)
		require.NoError(t, err)
		require.Len(t, claimed, 1, "delivered and dead-lettered rows are never claimed")
		assert.Equal(t, later.ID, claimed[0].ID)

		_, err = s.Webhooks.CompleteWebhookDelivery(ctx, a.ID, later.ID, model.WebhookResult{Status: model.WebhookRetrying, NextRetryAt: at(20000), Attempt: 1})
		require.NoError(t, err)
		claimed, err = s.Webhooks.ClaimWebhookDeliveries(ctx, at(20000), lease, 10)
		require.NoError(t, err)
		require.Len(t, claimed, 1, "retrying rows are claimed when due")
		assert.Equal(t, 2, claimed[0].Attempts)
	})

	t.Run("a completion after a lost lease is refused", func(t *testing.T) {
		s := newStores(t)
		a := newOrg(t, s)
		ctx := t.Context()
		e := storedEndpoint(ctx, t, s, a.ID, 1)
		d := newDelivery(t, &e, 1)
		require.NoError(t, s.Webhooks.EnqueueWebhookDeliveries(ctx, a.ID, []model.WebhookDelivery{d}))
		first, err := s.Webhooks.ClaimWebhookDeliveries(ctx, at(10), lease, 1)
		require.NoError(t, err)
		require.Len(t, first, 1)
		// The first lease expires; a second dispatcher claims and delivers.
		second, err := s.Webhooks.ClaimWebhookDeliveries(ctx, at(10).Add(lease), lease, 1)
		require.NoError(t, err)
		require.Len(t, second, 1)
		require.Equal(t, 2, second[0].Attempts)
		_, err = s.Webhooks.CompleteWebhookDelivery(ctx, a.ID, d.ID, model.WebhookResult{Status: model.WebhookDelivered, HTTPCode: 200, Attempt: second[0].Attempts})
		require.NoError(t, err)
		// The first dispatcher's late failure does not overwrite it.
		_, err = s.Webhooks.CompleteWebhookDelivery(ctx, a.ID, d.ID, model.WebhookResult{Status: model.WebhookRetrying, HTTPCode: 503, NextRetryAt: at(500), Attempt: first[0].Attempts})
		require.ErrorIs(t, err, model.ErrNotFound)
		got, err := s.Webhooks.GetWebhookDelivery(ctx, a.ID, d.ID)
		require.NoError(t, err)
		assert.Equal(t, model.WebhookDelivered, got.Status)
		assert.Equal(t, 200, got.LastHTTPCode)
		assert.Equal(t, 2, got.Attempts)

		// Even before the newer claim completes, the stale one is refused.
		d2 := newDelivery(t, &e, 2)
		require.NoError(t, s.Webhooks.EnqueueWebhookDeliveries(ctx, a.ID, []model.WebhookDelivery{d2}))
		first, err = s.Webhooks.ClaimWebhookDeliveries(ctx, at(1000), lease, 1)
		require.NoError(t, err)
		require.Len(t, first, 1)
		_, err = s.Webhooks.ClaimWebhookDeliveries(ctx, at(1000).Add(lease), lease, 1)
		require.NoError(t, err)
		_, err = s.Webhooks.CompleteWebhookDelivery(ctx, a.ID, d2.ID, model.WebhookResult{Status: model.WebhookDLQ, Attempt: first[0].Attempts})
		require.ErrorIs(t, err, model.ErrNotFound)
	})

	t.Run("claim limit, validation and concurrency", func(t *testing.T) {
		s := newStores(t)
		a := newOrg(t, s)
		ctx := t.Context()
		e := storedEndpoint(ctx, t, s, a.ID, 1)
		ds := make([]model.WebhookDelivery, 40)
		for i := range ds {
			ds[i] = newDelivery(t, &e, i)
		}
		require.NoError(t, s.Webhooks.EnqueueWebhookDeliveries(ctx, a.ID, ds))
		claimed, err := s.Webhooks.ClaimWebhookDeliveries(ctx, at(100), lease, 3)
		require.NoError(t, err)
		require.Len(t, claimed, 3)
		assert.Equal(t, ds[0].ID, claimed[0].ID)

		for _, bad := range []struct {
			now   time.Time
			lease time.Duration
			limit int
		}{{at(1), 0, 1}, {at(1), lease, 0}, {time.Time{}, lease, 1}} {
			_, err := s.Webhooks.ClaimWebhookDeliveries(ctx, bad.now, bad.lease, bad.limit)
			require.ErrorIs(t, err, model.ErrInvalid)
		}

		results := race(8, func(int) []model.WebhookDelivery {
			got, err := s.Webhooks.ClaimWebhookDeliveries(ctx, at(100), lease, 5)
			if err != nil {
				return nil
			}
			return got
		})
		seen := map[model.WebhookDeliveryID]bool{}
		total := 0
		for _, r := range results {
			for i := range r {
				assert.False(t, seen[r[i].ID], "a delivery is claimed once")
				seen[r[i].ID] = true
				total++
			}
		}
		assert.Equal(t, len(ds)-3, total, "every remaining delivery is claimed exactly once")
	})
}

// RunWebhookTxSuite checks the WebhookStore inside the Transactor: the
// claim only sees the transaction's tenant, and enqueued deliveries roll
// back with the transaction (the transactional outbox guarantee).
func RunWebhookTxSuite(t *testing.T, newDriver TxFactory) {
	t.Helper()
	t.Run("claim in a tenant transaction and rollback", func(t *testing.T) {
		s, tx := newDriver(t)
		a, b := newOrg(t, s), newOrg(t, s)
		ctx := t.Context()
		ea, eb := storedEndpoint(ctx, t, s, a.ID, 1), storedEndpoint(ctx, t, s, b.ID, 1)
		require.NoError(t, s.Webhooks.EnqueueWebhookDeliveries(ctx, a.ID, []model.WebhookDelivery{newDelivery(t, &ea, 1)}))
		require.NoError(t, s.Webhooks.EnqueueWebhookDeliveries(ctx, b.ID, []model.WebhookDelivery{newDelivery(t, &eb, 1)}))

		err := tx.InTenantTx(ctx, a.ID, func(ctx context.Context, tx ports.Stores) error {
			got, err := tx.Webhooks.ClaimWebhookDeliveries(ctx, at(10), time.Minute, 10)
			require.NoError(t, err)
			require.Len(t, got, 1)
			assert.Equal(t, a.ID, got[0].OrgID)
			_, err = tx.Webhooks.GetWebhookEndpoint(ctx, b.ID, eb.ID)
			require.ErrorIs(t, err, model.ErrNotFound, "bound to the transaction's tenant")
			return nil
		})
		require.NoError(t, err)

		rolled := newDelivery(t, &ea, 2)
		boom := errors.New("boom")
		err = tx.InTenantTx(ctx, a.ID, func(ctx context.Context, tx ports.Stores) error {
			require.NoError(t, tx.Webhooks.EnqueueWebhookDeliveries(ctx, a.ID, []model.WebhookDelivery{rolled}))
			return boom
		})
		require.ErrorIs(t, err, boom)
		_, err = s.Webhooks.GetWebhookDelivery(ctx, a.ID, rolled.ID)
		require.ErrorIs(t, err, model.ErrNotFound, "rolled back with the transaction")
	})

	t.Run("listed endpoints outlive a concurrent delete until commit", func(t *testing.T) {
		s, tx := newDriver(t)
		a := newOrg(t, s)
		ctx := t.Context()
		outside := ctx // not bound to the transaction below
		e := storedEndpoint(ctx, t, s, a.ID, 1)
		d := newDelivery(t, &e, 2)
		deleted := make(chan error, 1)
		err := tx.InTenantTx(ctx, a.ID, func(ctx context.Context, tx ports.Stores) error {
			listed, err := tx.Webhooks.ListSubscribedWebhookEndpoints(ctx, a.ID, []model.WebhookEventType{d.EventType})
			if err != nil || len(listed) != 1 {
				return fmt.Errorf("listed %d endpoints: %w", len(listed), err)
			}
			go func() { deleted <- s.Webhooks.DeleteWebhookEndpoint(outside, a.ID, e.ID) }()
			// Give the DELETE time to reach the endpoint row; a driver that
			// does not hold it would let the DELETE commit here.
			select {
			case err := <-deleted:
				return fmt.Errorf("the delete did not wait for the transaction: %w", err)
			case <-time.After(200 * time.Millisecond):
			}
			return tx.Webhooks.EnqueueWebhookDeliveries(ctx, a.ID, []model.WebhookDelivery{d})
		})
		require.NoError(t, err, "a listed endpoint cannot vanish before the fan-out commits")
		require.NoError(t, <-deleted, "the delete proceeds after the commit")
		_, err = s.Webhooks.GetWebhookDelivery(ctx, a.ID, d.ID)
		require.ErrorIs(t, err, model.ErrNotFound, "and removes the committed deliveries")
	})
}
