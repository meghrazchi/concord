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
	snapshot := &state{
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

		privacyExports: maps.Clone(st.privacyExports),
		auditBy:        make(map[model.OrgID][]model.AuditEventID, len(st.auditBy)),
		outbox:         maps.Clone(st.outbox),
		whEndpoints:    make(map[model.WebhookEndpointID]model.WebhookEndpoint, len(st.whEndpoints)),
		whDeliveries:   make(map[model.WebhookDeliveryID]model.WebhookDelivery, len(st.whDeliveries)),
		dnsConns:       make(map[model.DomainID]model.DNSConnection, len(st.dnsConns)),
		dnsLeases:      maps.Clone(st.dnsLeases),
		certificates:   maps.Clone(st.certificates),

		unmeteredMsgs:   slices.Clone(st.unmeteredMsgs),
		unmeteredEvents: slices.Clone(st.unmeteredEvents),
		usage:           maps.Clone(st.usage),

		txBodyPurgeDays: maps.Clone(st.txBodyPurgeDays),
		purgedOrgs:      clonePurgeRecords(st.purgedOrgs),
		purgeSeq:        st.purgeSeq,
		feedback:        maps.Clone(st.feedback),
		feedbackKeys:    maps.Clone(st.feedbackKeys),
		inbox:           st.inbox.clone(),
		sched:           st.sched.clone(),
		campaignRows:    st.campaignRows.clone(),
		contactTables:   st.contactTables.clone(),
		templates:       st.templates.clone(),
		billing:         st.billing.clone(),
		settings:        st.settings.clone(),
		claims:          st.claims.clone(),
		credits:         st.credits.clone(),
	}
	for k := range st.dnsConns {
		snapshot.dnsConns[k] = cloneDNSConnection(st.dnsConns[k])
	}
	for k := range st.whEndpoints {
		snapshot.whEndpoints[k] = cloneEndpoint(st.whEndpoints[k])
	}
	for k := range st.whDeliveries {
		snapshot.whDeliveries[k] = cloneDelivery(st.whDeliveries[k])
	}
	for k := range st.creds {
		snapshot.creds[k] = cloneCredential(st.creds[k])
	}
	for k, v := range st.dnsChecks {
		snapshot.dnsChecks[k] = cloneChecks(v)
	}
	for k, v := range st.dkimKeys {
		snapshot.dkimKeys[k] = cloneDKIMKeys(v)
	}
	for k := range st.messages {
		snapshot.messages[k] = cloneMessage(st.messages[k])
	}
	for k, v := range st.events {
		snapshot.events[k] = slices.Clone(v)
	}
	for k := range st.idem {
		rec := st.idem[k]
		rec.Response = slices.Clone(rec.Response)
		snapshot.idem[k] = rec
	}
	for k, v := range st.auditBy {
		snapshot.auditBy[k] = slices.Clone(v)
	}
	return snapshot
}
