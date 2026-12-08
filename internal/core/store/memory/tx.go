package memory

import (
	"context"
	"maps"
	"slices"
	"sync/atomic"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// InTenantTx implements ports.Transactor. Transactions are serialized: the
// store's write lock is held while fn runs, and a snapshot of every table is
// restored when fn fails or panics.
func (s *Store) InTenantTx(ctx context.Context, orgID model.OrgID, fn func(ctx context.Context, tx ports.Stores) error) error {
	if err := s.live(ctx); err != nil { // also rejects nested transactions
		return err
	}
	if orgID == "" || fn == nil {
		return model.Invalid("transaction", "org_id and fn are required")
	}
	s.rw.Lock()
	defer s.rw.Unlock()
	snapshot := s.clone()
	tx := &view{state: s.state, mu: noLock{}, tenant: orgID, done: new(atomic.Bool)}
	committed := false
	defer func() {
		tx.done.Store(true)
		if !committed {
			*s.state = *snapshot
		}
	}()
	if err := fn(context.WithValue(ctx, txKey{}, s.state), tx.stores()); err != nil {
		return err // fn's own error, unchanged
	}
	committed = true
	return nil
}

// clone returns a deep copy of the tables. Values that hold slices are
// copied too, because some writes (AppendEvents) update them in place.
func (st *state) clone() *state {
	c := &state{
		orgs:         maps.Clone(st.orgs),
		slugs:        maps.Clone(st.slugs),
		creds:        maps.Clone(st.creds),
		keyIDs:       maps.Clone(st.keyIDs),
		domains:      maps.Clone(st.domains),
		domainNames:  maps.Clone(st.domainNames),
		dnsChecks:    make(map[model.DomainID][]model.DNSCheck, len(st.dnsChecks)),
		dkimKeys:     make(map[model.DomainID][]model.DKIMKey, len(st.dkimKeys)),
		suppressions: maps.Clone(st.suppressions),
		supIndex:     maps.Clone(st.supIndex),
		messages:     make(map[model.MessageID]model.Message, len(st.messages)),
		events:       make(map[model.MessageID][]model.Event, len(st.events)),
		eventIDs:     maps.Clone(st.eventIDs),
		idem:         make(map[idemKey]model.IdempotencyRecord, len(st.idem)),
		audit:        maps.Clone(st.audit),
		auditBy:      make(map[model.OrgID][]model.AuditEventID, len(st.auditBy)),
		outbox:       maps.Clone(st.outbox),
		whEndpoints:  make(map[model.WebhookEndpointID]model.WebhookEndpoint, len(st.whEndpoints)),
		whDeliveries: make(map[model.WebhookDeliveryID]model.WebhookDelivery, len(st.whDeliveries)),
		dnsConns:     make(map[model.DomainID]model.DNSConnection, len(st.dnsConns)),
		dnsLeases:    maps.Clone(st.dnsLeases),

		unmeteredMsgs:   slices.Clone(st.unmeteredMsgs),
		unmeteredEvents: slices.Clone(st.unmeteredEvents),
		usage:           maps.Clone(st.usage),

		txBodyPurgeDays: maps.Clone(st.txBodyPurgeDays),
		feedback:        maps.Clone(st.feedback),
		feedbackKeys:    maps.Clone(st.feedbackKeys),
		inbox:           st.inbox.clone(),
	}
	for k := range st.dnsConns {
		c.dnsConns[k] = cloneDNSConnection(st.dnsConns[k])
	}
	for k := range st.whEndpoints {
		c.whEndpoints[k] = cloneEndpoint(st.whEndpoints[k])
	}
	for k := range st.whDeliveries {
		c.whDeliveries[k] = cloneDelivery(st.whDeliveries[k])
	}
	for k := range st.creds {
		c.creds[k] = cloneCredential(st.creds[k])
	}
	for k, v := range st.dnsChecks {
		c.dnsChecks[k] = cloneChecks(v)
	}
	for k, v := range st.dkimKeys {
		c.dkimKeys[k] = cloneDKIMKeys(v)
	}
	for k := range st.messages {
		c.messages[k] = cloneMessage(st.messages[k])
	}
	for k, v := range st.events {
		c.events[k] = slices.Clone(v)
	}
	for k := range st.idem {
		rec := st.idem[k]
		rec.Response = slices.Clone(rec.Response)
		c.idem[k] = rec
	}
	for k, v := range st.auditBy {
		c.auditBy[k] = slices.Clone(v)
	}
	return c
}
