package webhook

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/model"
)

func TestDomainEventsPublishesDocumentedTransitions(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	domainEvents := DomainEvents{Fanout: NewFanout(env.ids, env.clock)}
	sub := env.endpoint(env.adminA, "domain.verified", "domain.dns_degraded", "domain.ownership_lost", "domain.released", "domain.taken_over")
	other := env.endpoint(env.adminB, "domain.verified")
	domain := model.Domain{ID: "dom_1", OrgID: env.orgA, Name: "mail.example.org"}

	for _, tc := range []struct {
		from, to model.DomainStatus
		want     string
	}{
		{model.DomainPending, model.DomainActive, "domain.verified"},
		{model.DomainActive, model.DomainDegradedDNS, "domain.dns_degraded"},
		{model.DomainDegradedDNS, model.DomainActive, "domain.verified"},
		{model.DomainActive, model.DomainPaused, ""},
		{model.DomainActive, model.DomainPaused, "domain.ownership_lost"},
		{model.DomainActive, model.DomainActive, ""},
	} {
		domain.Status, domain.PausedReason = tc.to, ""
		if tc.want == "domain.ownership_lost" {
			domain.PausedReason = model.PausedOwnershipLost
		}
		seen := map[model.WebhookDeliveryID]bool{}
		for _, w := range env.deliveries(env.orgA, sub.Endpoint.ID) {
			seen[w.ID] = true
		}
		before := len(seen)
		require.NoError(t, domainEvents.DomainStatusChanged(t.Context(), env.stores, model.DomainStatusChange{Domain: domain, From: tc.from, At: epoch}))
		got := env.deliveries(env.orgA, sub.Endpoint.ID)
		if tc.want == "" {
			assert.Len(t, got, before, "%s -> %s has no webhook", tc.from, tc.to)
			continue
		}
		require.Len(t, got, before+1, "%s -> %s", tc.from, tc.to)
		// Deliveries list in ID order, which a fixed clock does not tie to
		// insertion order: pick the one this transition added.
		var added []byte
		for _, w := range got {
			if !seen[w.ID] {
				added = w.Payload
			}
		}
		var body struct {
			Type string            `json:"type"`
			Data map[string]string `json:"data"`
		}
		require.NoError(t, json.Unmarshal(added, &body))
		assert.Equal(t, tc.want, body.Type)
		assert.Equal(t, map[string]string{
			"domain_id": "dom_1", "domain": "mail.example.org", "status": string(tc.to), "previous_status": string(tc.from),
		}, body.Data)
	}
	assert.Empty(t, env.deliveries(env.orgB, other.Endpoint.ID), "another organization's endpoint gets nothing")
}

func TestDomainEndedPublishesTheOwningOrganizationsEvent(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	domainEvents := DomainEvents{Fanout: NewFanout(env.ids, env.clock)}
	sub := env.endpoint(env.adminA, "domain.released", "domain.taken_over")
	other := env.endpoint(env.adminB, "domain.released", "domain.taken_over")

	for _, tc := range []struct {
		reason model.DomainEndReason
		want   string
	}{
		{model.DomainReleased, "domain.released"},
		{model.DomainTakenOver, "domain.taken_over"},
		{model.DomainTransferred, "domain.taken_over"},
		{"unknown", ""},
	} {
		before := len(env.deliveries(env.orgA, sub.Endpoint.ID))
		end := model.DomainEnd{OrgID: env.orgA, DomainID: "dom_1", Name: "mail.example.org", Reason: tc.reason, At: epoch}
		require.NoError(t, domainEvents.DomainEnded(t.Context(), env.stores, end))
		got := env.deliveries(env.orgA, sub.Endpoint.ID)
		if tc.want == "" {
			assert.Len(t, got, before, "%q has no webhook", tc.reason)
			continue
		}
		require.Len(t, got, before+1, "%s", tc.reason)
	}
	deliveries := env.deliveries(env.orgA, sub.Endpoint.ID)
	types := make([]string, 0, len(deliveries))
	for _, delivery := range deliveries {
		var body struct {
			Type string         `json:"type"`
			Data map[string]any `json:"data"`
		}
		require.NoError(t, json.Unmarshal(delivery.Payload, &body))
		types = append(types, body.Type)
		assert.Equal(t, "mail.example.org", body.Data["domain"])
		assert.Equal(t, "dom_1", body.Data["domain_id"])
		assert.NotContains(t, body.Data, "org_id", "the event names nobody else")
	}
	assert.ElementsMatch(t, []string{"domain.released", "domain.taken_over", "domain.taken_over"}, types)
	assert.Empty(t, env.deliveries(env.orgB, other.Endpoint.ID), "another organization's endpoint gets nothing")
}

func TestPlanChangedPublishesToTheOwningOrganization(t *testing.T) {
	t.Parallel()
	env := newFixture(t)
	planEvents := PlanEvents{Fanout: NewFanout(env.ids, env.clock)}
	sub := env.endpoint(env.adminA, "plan.changed")
	other := env.endpoint(env.adminB, "plan.changed")

	require.NoError(t, planEvents.PlanChanged(t.Context(), env.stores, model.PlanChange{OrgID: env.orgA, From: "starter", To: "growth", At: epoch}))

	got := env.deliveries(env.orgA, sub.Endpoint.ID)
	require.Len(t, got, 1)
	var body struct {
		Type string            `json:"type"`
		Data map[string]string `json:"data"`
	}
	require.NoError(t, json.Unmarshal(got[0].Payload, &body))
	assert.Equal(t, "plan.changed", body.Type)
	assert.Equal(t, map[string]string{"plan": "growth", "previous_plan": "starter"}, body.Data)
	assert.Empty(t, env.deliveries(env.orgB, other.Endpoint.ID))
}
