package toolstest

import (
	"context"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

// InboxWrites returns copies of the recorded CreateMailbox and CreateAlias
// requests.
func (c *Core) InboxWrites() []proto.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]proto.Message, len(c.inboxWrites))
	for i, m := range c.inboxWrites {
		out[i] = proto.Clone(m)
	}
	return out
}

// pageOf returns one page of items: page_size items (default 50) from the
// offset the page token holds.
func pageOf[T any](items []T, p *corev1.PageRequest) ([]T, *corev1.PageResponse, error) {
	start := 0
	if tok := p.GetPageToken(); tok != "" {
		n, err := strconv.Atoi(tok)
		if err != nil || n < 0 || n > len(items) {
			return nil, nil, reason.Errorf(reason.InvalidArgument, "bad page token")
		}
		start = n
	}
	size := int(p.GetPageSize())
	if size <= 0 {
		size = 50
	}
	end := min(start+size, len(items))
	resp := &corev1.PageResponse{}
	if end < len(items) {
		resp.NextPageToken = strconv.Itoa(end)
	}
	return items[start:end], resp, nil
}

// inboxDomain checks the scope and returns the domain, which must exist;
// write also requires inbound mail to be enabled.
func (c *Core) inboxDomain(req connect.AnyRequest, scope, id string, write bool) (*corev1.Domain, error) {
	if err := c.authorize(req.Header(), scope); err != nil {
		return nil, err
	}
	d, err := c.domain(id)
	if err != nil {
		return nil, err
	}
	if write && !c.Inbound[id] {
		return nil, reason.Errorf(reason.InvalidArgument, "inbound mail is not enabled for this domain")
	}
	return d, nil
}

// ListMailboxes implements InboxService (inbox:read).
func (c *Core) ListMailboxes(_ context.Context, req *connect.Request[corev1.ListMailboxesRequest]) (*connect.Response[corev1.ListMailboxesResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := c.inboxDomain(req, "inbox:read", req.Msg.GetDomainId(), false); err != nil {
		return nil, err
	}
	items, page, err := pageOf(c.Mailboxes[req.Msg.GetDomainId()], req.Msg.GetPage())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListMailboxesResponse{Mailboxes: items, Page: page}), nil
}

// ListAliases implements InboxService (inbox:read).
func (c *Core) ListAliases(_ context.Context, req *connect.Request[corev1.ListAliasesRequest]) (*connect.Response[corev1.ListAliasesResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := c.inboxDomain(req, "inbox:read", req.Msg.GetDomainId(), false); err != nil {
		return nil, err
	}
	items, page, err := pageOf(c.Aliases[req.Msg.GetDomainId()], req.Msg.GetPage())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListAliasesResponse{Aliases: items, Page: page}), nil
}

// ListInboundRoutes implements InboxService (inbox:read).
func (c *Core) ListInboundRoutes(_ context.Context, req *connect.Request[corev1.ListInboundRoutesRequest]) (*connect.Response[corev1.ListInboundRoutesResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := c.inboxDomain(req, "inbox:read", req.Msg.GetDomainId(), false); err != nil {
		return nil, err
	}
	items, page, err := pageOf(c.Routes[req.Msg.GetDomainId()], req.Msg.GetPage())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&corev1.ListInboundRoutesResponse{Routes: items, Page: page}), nil
}

// taken reports whether the local part is used by a mailbox or alias of the
// domain.
func (c *Core) taken(domainID, local string) bool {
	for _, m := range c.Mailboxes[domainID] {
		if m.GetLocalPart() == local {
			return true
		}
	}
	for _, a := range c.Aliases[domainID] {
		if a.GetLocalPart() == local {
			return true
		}
	}
	return false
}

// CreateMailbox implements InboxService (inbox:write): it requires an
// idempotency key and inbound mail, and refuses a taken address.
func (c *Core) CreateMailbox(_ context.Context, req *connect.Request[corev1.CreateMailboxRequest]) (*connect.Response[corev1.CreateMailboxResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	domain, err := c.inboxDomain(req, "inbox:write", req.Msg.GetDomainId(), true)
	if err != nil {
		return nil, err
	}
	if req.Msg.GetIdempotencyKey() == "" {
		return nil, reason.Errorf(reason.InvalidArgument, "idempotency_key is required")
	}
	local := strings.ToLower(req.Msg.GetLocalPart())
	if c.taken(domain.GetId(), local) {
		return nil, reason.Errorf(reason.AlreadyExists, "the address is taken")
	}
	c.inboxWrites = append(c.inboxWrites, proto.CloneOf(req.Msg))
	quota := req.Msg.GetQuotaBytes()
	if quota == 0 {
		quota = 10 << 30
	}
	ts := timestamppb.New(mustTime())
	m := &corev1.Mailbox{
		Id: "mbx_" + strconv.Itoa(len(c.inboxWrites)+10), DomainId: domain.GetId(), LocalPart: local, Address: local + "@" + domain.GetName(),
		QuotaBytes: quota, Active: true, Status: corev1.MailboxStatus_MAILBOX_STATUS_PROVISIONING, CreateTime: ts, UpdateTime: ts,
	}
	c.Mailboxes[domain.GetId()] = append([]*corev1.Mailbox{m}, c.Mailboxes[domain.GetId()]...)
	return connect.NewResponse(&corev1.CreateMailboxResponse{Mailbox: proto.CloneOf(m)}), nil
}

// CreateAlias implements InboxService (inbox:write), like CreateMailbox.
func (c *Core) CreateAlias(_ context.Context, req *connect.Request[corev1.CreateAliasRequest]) (*connect.Response[corev1.CreateAliasResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	domain, err := c.inboxDomain(req, "inbox:write", req.Msg.GetDomainId(), true)
	if err != nil {
		return nil, err
	}
	if req.Msg.GetIdempotencyKey() == "" {
		return nil, reason.Errorf(reason.InvalidArgument, "idempotency_key is required")
	}
	local := strings.ToLower(req.Msg.GetLocalPart())
	if c.taken(domain.GetId(), local) {
		return nil, reason.Errorf(reason.AlreadyExists, "the address is taken")
	}
	c.inboxWrites = append(c.inboxWrites, proto.CloneOf(req.Msg))
	a := &corev1.Alias{
		Id: "als_" + strconv.Itoa(len(c.inboxWrites)+10), DomainId: domain.GetId(), LocalPart: local, Address: local + "@" + domain.GetName(),
		Targets: append([]string{}, req.Msg.GetTargets()...), CreateTime: timestamppb.New(mustTime()),
	}
	c.Aliases[domain.GetId()] = append([]*corev1.Alias{a}, c.Aliases[domain.GetId()]...)
	return connect.NewResponse(&corev1.CreateAliasResponse{Alias: proto.CloneOf(a)}), nil
}

// SearchMail implements InboxService (mail:search): it returns MailHits,
// paged, and records the query.
func (c *Core) SearchMail(_ context.Context, req *connect.Request[corev1.SearchMailRequest]) (*connect.Response[corev1.SearchMailResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.authorize(req.Header(), "mail:search"); err != nil {
		return nil, err
	}
	c.SearchQueries = append(c.SearchQueries, req.Msg.GetQuery())
	items, page, err := pageOf(c.MailHits, req.Msg.GetPage())
	if err != nil {
		return nil, err
	}
	total := int32(len(c.MailHits)) //nolint:gosec // a test fixture is small
	return connect.NewResponse(&corev1.SearchMailResponse{Hits: items, Page: page, EstimatedTotal: total}), nil
}
