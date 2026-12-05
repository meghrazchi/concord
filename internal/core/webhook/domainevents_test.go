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
	f := newFixture(t)
	ev := DomainEvents{Fanout: NewFanout(f.ids, f.clock)}
	sub := f.endpoint(f.adminA, "domain.verified", "domain.dns_degraded")
	other := f.endpoint(f.adminB, "domain.verified")
	d := model.Domain{ID: "dom_1", OrgID: f.orgA, Name: "mail.example.org"}

	for _, c := range []struct {
		from, to model.DomainStatus
		want     string
	}{
		{model.DomainPending, model.DomainActive, "domain.verified"},
		{model.DomainActive, model.DomainDegradedDNS, "domain.dns_degraded"},
		{model.DomainDegradedDNS, model.DomainActive, "domain.verified"},
		{model.DomainActive, model.DomainPaused, ""},
		{model.DomainActive, model.DomainActive, ""},
	} {
		d.Status = c.to
		seen := map[model.WebhookDeliveryID]bool{}
		for _, w := range f.deliveries(f.orgA, sub.Endpoint.ID) {
			seen[w.ID] = true
		}
		before := len(seen)
		require.NoError(t, ev.DomainStatusChanged(t.Context(), f.stores, model.DomainStatusChange{Domain: d, From: c.from, At: epoch}))
		got := f.deliveries(f.orgA, sub.Endpoint.ID)
		if c.want == "" {
			assert.Len(t, got, before, "%s -> %s has no webhook", c.from, c.to)
			continue
		}
		require.Len(t, got, before+1, "%s -> %s", c.from, c.to)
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
		assert.Equal(t, c.want, body.Type)
		assert.Equal(t, map[string]string{
			"domain_id": "dom_1", "domain": "mail.example.org", "status": string(c.to), "previous_status": string(c.from),
		}, body.Data)
	}
	assert.Empty(t, f.deliveries(f.orgB, other.Endpoint.ID), "another organization's endpoint gets nothing")
}
