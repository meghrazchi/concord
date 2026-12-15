package memory

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/ports"
)

// contactTables are the contact, audience and import tables.
type contactTables struct {
	contacts map[model.ContactID]model.Contact
	// byEmail maps (organization, lower-case address) to the contact.
	byEmail   map[contactEmailKey]model.ContactID
	audiences map[model.AudienceID]model.Audience
	// audienceNames maps (organization, name) to the audience.
	audienceNames map[audienceNameKey]model.AudienceID
	members       map[model.AudienceID]map[model.ContactID]time.Time
	importJobs    map[model.ImportJobID]model.ImportJob
}

type contactEmailKey struct {
	org   model.OrgID
	email string
}

type audienceNameKey struct {
	org  model.OrgID
	name string
}

func newContactTables() contactTables {
	return contactTables{
		contacts:      map[model.ContactID]model.Contact{},
		byEmail:       map[contactEmailKey]model.ContactID{},
		audiences:     map[model.AudienceID]model.Audience{},
		audienceNames: map[audienceNameKey]model.AudienceID{},
		members:       map[model.AudienceID]map[model.ContactID]time.Time{},
		importJobs:    map[model.ImportJobID]model.ImportJob{},
	}
}

func (t contactTables) clone() contactTables {
	out := contactTables{
		contacts:      make(map[model.ContactID]model.Contact, len(t.contacts)),
		byEmail:       maps.Clone(t.byEmail),
		audiences:     maps.Clone(t.audiences),
		audienceNames: maps.Clone(t.audienceNames),
		members:       make(map[model.AudienceID]map[model.ContactID]time.Time, len(t.members)),
		importJobs:    make(map[model.ImportJobID]model.ImportJob, len(t.importJobs)),
	}
	for id := range t.contacts {
		out.contacts[id] = cloneContact(t.contacts[id])
	}
	for id, set := range t.members {
		out.members[id] = maps.Clone(set)
	}
	for id := range t.importJobs {
		out.importJobs[id] = cloneImportJob(t.importJobs[id])
	}
	return out
}

func cloneContact(c model.Contact) model.Contact {
	c.Attributes = model.CloneAttributes(c.Attributes)
	return c
}

func cloneImportJob(j model.ImportJob) model.ImportJob {
	j.Errors = slices.Clone(j.Errors)
	return j
}

// canonicalAttributes round-trips attributes through JSON, as a database
// column does: numbers become float64 and every value is plain JSON data.
func canonicalAttributes(attributes map[string]any) (map[string]any, error) {
	raw, err := json.Marshal(attributes)
	if err != nil {
		return nil, model.Invalid("attributes", "must be JSON")
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, model.Invalid("attributes", "must be a JSON object")
	}
	return out, nil
}

// checkContactUpsert validates the input of one upsert.
func checkContactUpsert(in *model.ContactUpsert) error {
	if in.ID == "" || in.Email == "" || in.At.IsZero() {
		return model.Invalid("contact", "id, email and time are required")
	}
	if !in.Status.Valid() {
		return model.Invalid("status", "unknown contact status")
	}
	if in.Consent.Source == "" || in.Consent.At.IsZero() {
		return model.Invalid("consent", "source and time are required")
	}
	return nil
}

// UpsertContacts implements ports.ContactStore.
func (s *view) UpsertContacts(ctx context.Context, orgID model.OrgID, contacts []model.ContactUpsert) ([]model.ContactUpsertResult, error) {
	if err := s.live(ctx); err != nil {
		return nil, err
	}
	if err := s.scope(orgID); err != nil {
		return nil, err
	}
	if len(contacts) == 0 || len(contacts) > ports.MaxContactUpsertBatch {
		return nil, model.Invalid("contacts", "between 1 and the batch limit contacts are required")
	}
	seen := make(map[string]struct{}, len(contacts))
	for i := range contacts {
		if err := checkContactUpsert(&contacts[i]); err != nil {
			return nil, err
		}
		if _, dup := seen[fold(contacts[i].Email)]; dup {
			return nil, model.Invalid("contacts", "an address appears twice in one batch")
		}
		seen[fold(contacts[i].Email)] = struct{}{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.requireOrg(orgID); err != nil {
		return nil, err
	}
	// Check everything before writing: the batch is atomic.
	attributes := make([]map[string]any, len(contacts))
	for i := range contacts {
		var err error
		if attributes[i], err = canonicalAttributes(contacts[i].Attributes); err != nil {
			return nil, err
		}
		if _, taken := s.contacts[contacts[i].ID]; taken {
			if existing, ok := s.byEmail[contactEmailKey{orgID, fold(contacts[i].Email)}]; !ok || existing != contacts[i].ID {
				return nil, conflict("contact id")
			}
		}
	}
	out := make([]model.ContactUpsertResult, len(contacts))
	for i := range contacts {
		out[i] = s.upsertContact(orgID, &contacts[i], attributes[i])
	}
	return out, nil
}

// upsertContact writes one contact; it must be called with s.mu held.
func (s *view) upsertContact(orgID model.OrgID, in *model.ContactUpsert, attributes map[string]any) model.ContactUpsertResult {
	key := contactEmailKey{orgID, fold(in.Email)}
	if id, ok := s.byEmail[key]; ok {
		c := s.contacts[id]
		c.Attributes, c.Timezone, c.Consent, c.UpdatedAt = attributes, in.Timezone, in.Consent, in.At
		s.contacts[id] = c
		return model.ContactUpsertResult{Contact: cloneContact(c)}
	}
	c := model.Contact{
		ID: in.ID, OrgID: orgID, Email: in.Email, Attributes: attributes, Timezone: in.Timezone, Status: in.Status,
		Consent: in.Consent, DoubleOptInAt: in.DoubleOptInAt, CreatedAt: in.At, UpdatedAt: in.At,
	}
	s.contacts[c.ID] = c
	s.byEmail[key] = c.ID
	return model.ContactUpsertResult{Contact: cloneContact(c), Created: true}
}

// contact must be called with s.mu held.
func (s *view) contact(orgID model.OrgID, id model.ContactID) (model.Contact, error) {
	c, ok := s.contacts[id]
	if !ok || c.OrgID != orgID {
		return model.Contact{}, notFound("contact")
	}
	return c, nil
}

// GetContact implements ports.ContactStore.
func (s *view) GetContact(ctx context.Context, orgID model.OrgID, id model.ContactID) (model.Contact, error) {
	if err := s.live(ctx); err != nil {
		return model.Contact{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Contact{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, err := s.contact(orgID, id)
	return cloneContact(c), err
}

// FindContactByEmail implements ports.ContactStore.
func (s *view) FindContactByEmail(ctx context.Context, orgID model.OrgID, email string) (model.Contact, error) {
	if err := s.live(ctx); err != nil {
		return model.Contact{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Contact{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	id, ok := s.byEmail[contactEmailKey{orgID, fold(email)}]
	if !ok {
		return model.Contact{}, notFound("contact")
	}
	return cloneContact(s.contacts[id]), nil
}

// audienceMembers returns the members of a static audience (nil for none
// named); it must be called with s.mu held.
func (s *view) audienceMembers(orgID model.OrgID, id model.AudienceID) (map[model.ContactID]time.Time, error) {
	if id == "" {
		return nil, nil //nolint:nilnil // no audience named: no member filter
	}
	audience, ok := s.audiences[id]
	if !ok || audience.OrgID != orgID {
		return nil, notFound("audience")
	}
	if audience.Kind == model.AudienceSegment {
		return nil, model.Invalid("audience", "a segment audience has no stored members; filter by its segment")
	}
	return s.members[id], nil
}

// filteredContacts returns the contacts of orgID matching filter; it must be
// called with s.mu held.
func (s *view) filteredContacts(orgID model.OrgID, filter model.ContactFilter) ([]model.Contact, error) {
	if filter.Status != "" && !filter.Status.Valid() {
		return nil, model.Invalid("status", "unknown contact status")
	}
	if filter.Segment != nil {
		if err := filter.Segment.Validate(); err != nil {
			return nil, err //nolint:wrapcheck // a model validation error
		}
	}
	members, err := s.audienceMembers(orgID, filter.AudienceID)
	if err != nil {
		return nil, err
	}
	var out []model.Contact
	for id := range s.contacts {
		contact := s.contacts[id]
		if contact.OrgID != orgID || (filter.Status != "" && contact.Status != filter.Status) {
			continue
		}
		if _, member := members[id]; filter.AudienceID != "" && !member {
			continue
		}
		if filter.Segment != nil && !filter.Segment.Match(&contact) {
			continue
		}
		out = append(out, contact)
	}
	return out, nil
}

// ListContacts implements ports.ContactStore.
func (s *view) ListContacts(ctx context.Context, orgID model.OrgID, filter model.ContactFilter, page model.PageRequest) (model.Page[model.Contact], error) {
	if err := s.live(ctx); err != nil {
		return model.Page[model.Contact]{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Page[model.Contact]{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	items, err := s.filteredContacts(orgID, filter)
	if err != nil {
		return model.Page[model.Contact]{}, err
	}
	out, err := paginate(items, func(c model.Contact) sortKey { return sortKey{c.CreatedAt, string(c.ID)} }, true, page)
	if err != nil {
		return model.Page[model.Contact]{}, err
	}
	for i := range out.Items {
		out.Items[i] = cloneContact(out.Items[i])
	}
	return out, nil
}

// CountContacts implements ports.ContactStore.
func (s *view) CountContacts(ctx context.Context, orgID model.OrgID, filter model.ContactFilter) (int, error) {
	if err := s.live(ctx); err != nil {
		return 0, err
	}
	if err := s.scope(orgID); err != nil {
		return 0, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	items, err := s.filteredContacts(orgID, filter)
	return len(items), err
}

// SetContactStatus implements ports.ContactStore.
func (s *view) SetContactStatus(ctx context.Context, orgID model.OrgID, id model.ContactID, change model.ContactStatusChange) (model.Contact, error) {
	if err := s.live(ctx); err != nil {
		return model.Contact{}, err
	}
	if err := s.scope(orgID); err != nil {
		return model.Contact{}, err
	}
	if !change.To.Valid() || change.At.IsZero() {
		return model.Contact{}, model.Invalid("status", "a known status and a time are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.contact(orgID, id)
	if err != nil {
		return model.Contact{}, err
	}
	if !c.Status.CanTransition(change.To) {
		return model.Contact{}, conflict("contact status")
	}
	applyStatusChange(&c, change)
	s.contacts[id] = c
	return cloneContact(c), nil
}

// applyStatusChange applies change to c.
func applyStatusChange(c *model.Contact, change model.ContactStatusChange) {
	c.Status, c.UpdatedAt = change.To, change.At
	if !change.ConfirmedAt.IsZero() {
		c.DoubleOptInAt = change.ConfirmedAt
	}
	if change.Consent.Source != "" {
		c.Consent = change.Consent
	}
}

// SetContactStatusByEmail implements ports.ContactStore.
func (s *view) SetContactStatusByEmail(ctx context.Context, orgID model.OrgID, email string, status model.ContactStatus, changedAt time.Time) (bool, error) {
	if err := s.live(ctx); err != nil {
		return false, err
	}
	if err := s.scope(orgID); err != nil {
		return false, err
	}
	if !status.Valid() || changedAt.IsZero() {
		return false, model.Invalid("status", "a known status and a time are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.byEmail[contactEmailKey{orgID, fold(email)}]
	if !ok {
		return false, nil
	}
	c := s.contacts[id]
	if c.Status == status || !c.Status.CanTransition(status) {
		return false, nil
	}
	applyStatusChange(&c, model.ContactStatusChange{To: status, At: changedAt})
	s.contacts[id] = c
	return true, nil
}

// DeleteContact implements ports.ContactStore.
func (s *view) DeleteContact(ctx context.Context, orgID model.OrgID, id model.ContactID) error {
	if err := s.live(ctx); err != nil {
		return err
	}
	if err := s.scope(orgID); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.contact(orgID, id)
	if err != nil {
		return err
	}
	s.removeContact(&c)
	return nil
}

// removeContact deletes a contact and its memberships; it must be called
// with s.mu held.
func (s *view) removeContact(c *model.Contact) {
	delete(s.contacts, c.ID)
	delete(s.byEmail, contactEmailKey{c.OrgID, fold(c.Email)})
	for _, set := range s.members {
		delete(set, c.ID)
	}
}

// DeleteContactByEmail implements ports.ContactStore.
func (s *view) DeleteContactByEmail(ctx context.Context, orgID model.OrgID, email string) (bool, error) {
	if err := s.live(ctx); err != nil {
		return false, err
	}
	if err := s.scope(orgID); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.byEmail[contactEmailKey{orgID, fold(email)}]
	if !ok {
		return false, nil
	}
	c := s.contacts[id]
	s.removeContact(&c)
	return true, nil
}

// removeOrganizationContacts deletes every contact row of an organization,
// like the foreign keys with ON DELETE CASCADE; it must be called with s.mu
// held.
func (s *view) removeOrganizationContacts(id model.OrgID) {
	deleteWhere(s.contacts, func(_ model.ContactID, c model.Contact) bool { return c.OrgID == id })
	deleteWhere(s.byEmail, func(key contactEmailKey, _ model.ContactID) bool { return key.org == id })
	deleteWhere(s.audiences, func(_ model.AudienceID, a model.Audience) bool { return a.OrgID == id })
	deleteWhere(s.audienceNames, func(key audienceNameKey, _ model.AudienceID) bool { return key.org == id })
	deleteWhere(s.members, func(audience model.AudienceID, _ map[model.ContactID]time.Time) bool {
		_, ok := s.audiences[audience]
		return !ok
	})
	deleteWhere(s.importJobs, func(_ model.ImportJobID, j model.ImportJob) bool { return j.OrgID == id })
}
