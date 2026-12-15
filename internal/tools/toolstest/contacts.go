package toolstest

import (
	"context"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// ContactUpserts returns copies of the recorded UpsertContact requests.
func (c *Core) ContactUpserts() []proto.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]proto.Message, len(c.contactUpserts))
	for i, request := range c.contactUpserts {
		out[i] = proto.Clone(request)
	}
	return out
}

// UpsertContact implements ContactService (contact:write): a new email is
// appended to Contacts, a known one is updated in place.
func (c *Core) UpsertContact(_ context.Context, req *connect.Request[corev1.UpsertContactRequest]) (*connect.Response[corev1.UpsertContactResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.authorize(req.Header(), "contact:write"); err != nil {
		return nil, err
	}
	msg := req.Msg
	c.contactUpserts = append(c.contactUpserts, proto.Clone(msg))
	status := corev1.ContactStatus_CONTACT_STATUS_PENDING
	if msg.GetProvenance() == corev1.ConsentProvenance_CONSENT_PROVENANCE_KNOWN {
		status = corev1.ContactStatus_CONTACT_STATUS_SUBSCRIBED
	}
	for _, existing := range c.Contacts {
		if existing.GetEmail() == msg.GetEmail() {
			existing.Attributes, existing.Timezone = msg.GetAttributes(), msg.GetTimezone()
			return connect.NewResponse(&corev1.UpsertContactResponse{Contact: existing}), nil
		}
	}
	created := &corev1.Contact{
		Id: "ctc_" + msg.GetEmail(), Email: msg.GetEmail(), Attributes: msg.GetAttributes(),
		Timezone: msg.GetTimezone(), Status: status, Consent: msg.GetConsent(),
	}
	c.Contacts = append(c.Contacts, created)
	return connect.NewResponse(&corev1.UpsertContactResponse{Contact: created, Created: true}), nil
}

// GetContact implements ContactService (contact:read).
func (c *Core) GetContact(_ context.Context, req *connect.Request[corev1.GetContactRequest]) (*connect.Response[corev1.GetContactResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.authorize(req.Header(), "contact:read"); err != nil {
		return nil, err
	}
	for _, contact := range c.Contacts {
		if contact.GetId() == req.Msg.GetContactId() {
			return connect.NewResponse(&corev1.GetContactResponse{Contact: contact}), nil
		}
	}
	return nil, reason.Errorf(reason.NotFound, "contact not found")
}

// ListContacts implements ContactService (contact:read); it filters by
// status and pages the result.
func (c *Core) ListContacts(_ context.Context, req *connect.Request[corev1.ListContactsRequest]) (*connect.Response[corev1.ListContactsResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.authorize(req.Header(), "contact:read"); err != nil {
		return nil, err
	}
	var matching []*corev1.Contact
	for _, contact := range c.Contacts {
		if want := req.Msg.GetStatus(); want == corev1.ContactStatus_CONTACT_STATUS_UNSPECIFIED || contact.GetStatus() == want {
			matching = append(matching, contact)
		}
	}
	items, page, err := pageOf(matching, req.Msg.GetPage())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListContactsResponse{Contacts: items, Page: page}), nil
}

// ListAudiences implements ContactService (contact:read).
func (c *Core) ListAudiences(_ context.Context, req *connect.Request[corev1.ListAudiencesRequest]) (*connect.Response[corev1.ListAudiencesResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.authorize(req.Header(), "contact:read"); err != nil {
		return nil, err
	}
	items, page, err := pageOf(c.ContactAudiences, req.Msg.GetPage())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListAudiencesResponse{Audiences: items, Page: page}), nil
}
