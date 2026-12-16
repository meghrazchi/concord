package concord

import (
	"context"
	"net/http"
	"time"
)

// DomainDispute is a dispute of a domain name registered by someone else.
type DomainDispute struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Status is "open" until Concord staff decide, then "transferred" (the
	// name moved to your organization) or "rejected".
	Status     string     `json:"status"`
	CreatedAt  *time.Time `json:"created_at"`
	ResolvedAt *time.Time `json:"resolved_at"`
	// Record is the ownership record to publish as evidence at
	// _concord.<name>; it carries a token only your organization has.
	Record DNSRecord `json:"record"`
}

// OpenDomainDisputeRequest is the body of POST /v1/domain-disputes.
type OpenDomainDisputeRequest struct {
	// Name is the disputed domain name.
	Name string `json:"name"`
	// Contact is how Concord staff reach your organization (free text, at
	// most 1000 bytes).
	Contact string `json:"contact"`
}

// OpenDomainDispute disputes a domain name that another organization
// registered although yours owns it (POST /v1/domain-disputes). It returns
// the dispute and the ownership record to publish as evidence; Concord staff
// decide. The answer is the same for any name, so a dispute reveals nothing
// about who has it. Repeating the call for a name with an open dispute
// returns that dispute. It needs the dns:write scope and a key that is not
// bound to one domain.
func (c *Client) OpenDomainDispute(ctx context.Context, req *OpenDomainDisputeRequest, opts ...CallOption) (*DomainDispute, error) {
	if req == nil {
		return nil, requireID("request", "")
	}
	if err := requireID("domain name", req.Name); err != nil {
		return nil, err
	}
	var out DomainDispute
	if err := c.do(ctx, http.MethodPost, "/v1/domain-disputes", nil, req, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}
