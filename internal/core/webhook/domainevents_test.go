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
	sub := env.endpoint(env.adminA, "domain.verified", "domain.dns_degraded")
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
		{model.DomainActive, model.DomainActive, ""},
	} {
		domain.Status = tc.to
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
