package reconcile

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"connectrpc.com/connect"
	"golang.org/x/sync/errgroup"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/inbox/mailstore"
)

// pageSize is the page size asked of the core (it serves at most 1000).
const pageSize = 1000

// maxPages bounds one listing, so a core that never ends a listing cannot
// hold a pass forever.
const maxPages = 10000

// Sync is the part of the InboxSyncService client the reconciler uses.
type Sync interface {
	ListInboundDomains(context.Context, *connect.Request[corev1.ListInboundDomainsRequest]) (*connect.Response[corev1.ListInboundDomainsResponse], error)
	ListDomainMailboxes(context.Context, *connect.Request[corev1.ListDomainMailboxesRequest]) (*connect.Response[corev1.ListDomainMailboxesResponse], error)
	ListDomainAliases(context.Context, *connect.Request[corev1.ListDomainAliasesRequest]) (*connect.Response[corev1.ListDomainAliasesResponse], error)
	ReportMailboxStatus(context.Context, *connect.Request[corev1.ReportMailboxStatusRequest]) (*connect.Response[corev1.ReportMailboxStatusResponse], error)
}

// fetchError is a failed read of the desired state.
type fetchError struct {
	op  string
	err error
}

func (e *fetchError) Error() string { return fmt.Sprintf("reconcile: %s: %v", e.op, e.err) }
func (e *fetchError) Unwrap() error { return e.err }

// domainState is one domain's desired state as the core reports it.
type domainState struct {
	domain    *corev1.InboundDomain
	mailboxes []*corev1.Mailbox
	aliases   []*corev1.Alias
	hasRoutes bool
}

// desired is the whole desired state.
type desired struct {
	principals map[mailstore.Key]mailstore.Principal
	// mailboxes by account key, for status reports.
	mailboxes map[mailstore.Key]mailboxRef
}

type mailboxRef struct {
	orgID string
	mbx   *corev1.Mailbox
}

// fetch reads the desired state of the shard. Any failure aborts: a
// partial desired state must never drive deletions.
func (r *Reconciler) fetch(ctx context.Context) ([]domainState, error) {
	var domains []*corev1.InboundDomain
	token := ""
	for range maxPages {
		resp, err := r.sync.ListInboundDomains(ctx, connect.NewRequest(&corev1.ListInboundDomainsRequest{
			Shard: r.shard, Page: &corev1.PageRequest{PageSize: pageSize, PageToken: token},
		}))
		if err != nil {
			return nil, &fetchError{op: "list_domains", err: err}
		}
		domains = append(domains, resp.Msg.GetDomains()...)
		if token = resp.Msg.GetPage().GetNextPageToken(); token == "" {
			break
		}
	}
	if token != "" {
		return nil, &fetchError{op: "list_domains", err: errTooManyPages}
	}

	states := make([]domainState, len(domains))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(r.concurrency)
	for i, d := range domains {
		g.Go(func() error {
			st, err := r.fetchDomain(gctx, d)
			if err != nil {
				return err
			}
			states[i] = st
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, fmt.Errorf("read desired state: %w", err)
	}
	return states, nil
}

func (r *Reconciler) fetchDomain(ctx context.Context, d *corev1.InboundDomain) (domainState, error) {
	st := domainState{domain: d}
	token := ""
	for range maxPages {
		resp, err := r.sync.ListDomainMailboxes(ctx, connect.NewRequest(&corev1.ListDomainMailboxesRequest{
			OrgId: d.GetOrgId(), DomainId: d.GetDomainId(), Page: &corev1.PageRequest{PageSize: pageSize, PageToken: token},
		}))
		if err != nil {
			return st, &fetchError{op: "list_mailboxes", err: err}
		}
		st.mailboxes = append(st.mailboxes, resp.Msg.GetMailboxes()...)
		if token = resp.Msg.GetPage().GetNextPageToken(); token == "" {
			break
		}
	}
	if token != "" {
		return st, &fetchError{op: "list_mailboxes", err: errTooManyPages}
	}
	for range maxPages {
		resp, err := r.sync.ListDomainAliases(ctx, connect.NewRequest(&corev1.ListDomainAliasesRequest{
			OrgId: d.GetOrgId(), DomainId: d.GetDomainId(), Page: &corev1.PageRequest{PageSize: pageSize, PageToken: token},
		}))
		if err != nil {
			return st, &fetchError{op: "list_aliases", err: err}
		}
		st.aliases = append(st.aliases, resp.Msg.GetAliases()...)
		st.hasRoutes = st.hasRoutes || resp.Msg.GetHasRoutes()
		if token = resp.Msg.GetPage().GetNextPageToken(); token == "" {
			break
		}
	}
	if token != "" {
		return st, &fetchError{op: "list_aliases", err: errTooManyPages}
	}
	return st, nil
}

// Names of the lists the reconciler manages.
const (
	aliasListPrefix  = "concord-alias-"
	routesListPrefix = "concord-routes-"
)

// build turns the core's state into principals.
//
//   - one domain principal per domain;
//   - one account per mailbox, named by its address, receiving it, with
//     its quota. An inactive mailbox keeps its account and data but cannot
//     log in and receives nothing (no addresses);
//   - one list per alias, receiving the alias address ("@domain" for the
//     catch-all "*"), delivering to the targets that are active managed
//     accounts (other targets are skipped: forwarding outside the platform
//     is not done by the mail server);
//   - when a domain has inbound routes and no catch-all alias, a list with
//     no members receiving "@domain", so the server accepts route
//     addresses (the MTA hook takes them out of the delivery).
func build(states []domainState) desired {
	out := desired{principals: map[mailstore.Key]mailstore.Principal{}, mailboxes: map[mailstore.Key]mailboxRef{}}
	active := activeMailboxes(states)
	for _, st := range states {
		name := strings.ToLower(st.domain.GetName())
		out.add(mailstore.Principal{Kind: mailstore.KindDomain, Name: name, Ref: st.domain.GetDomainId()})
		for _, m := range st.mailboxes {
			p := mailstore.Principal{
				Kind: mailstore.KindAccount, Name: m.GetAddress(), Ref: m.GetId(),
				QuotaBytes: m.GetQuotaBytes(), Login: m.GetActive(),
			}
			if m.GetActive() {
				p.Emails = []string{m.GetAddress()}
			}
			out.add(p)
			out.mailboxes[p.Key()] = mailboxRef{orgID: st.domain.GetOrgId(), mbx: m}
		}
		catchAll := false
		for _, a := range st.aliases {
			p := aliasList(a, name, active)
			catchAll = catchAll || a.GetLocalPart() == "*"
			out.add(p)
		}
		if st.hasRoutes && !catchAll {
			out.add(mailstore.Principal{
				Kind: mailstore.KindList, Name: routesListPrefix + name, Ref: st.domain.GetDomainId(),
				Emails: []string{"@" + name},
			})
		}
	}
	return out
}

// add normalizes p and records it.
func (d desired) add(p mailstore.Principal) {
	p.Normalize()
	d.principals[p.Key()] = p
}

// activeMailboxes is the set of active mailbox addresses, lower-cased.
func activeMailboxes(states []domainState) map[string]bool {
	active := map[string]bool{}
	for _, st := range states {
		for _, m := range st.mailboxes {
			if m.GetActive() {
				active[strings.ToLower(m.GetAddress())] = true
			}
		}
	}
	return active
}

// aliasList is the list principal of an alias on domain name; only
// active managed mailboxes are members.
func aliasList(a *corev1.Alias, name string, active map[string]bool) mailstore.Principal {
	addr := a.GetAddress()
	if a.GetLocalPart() == "*" {
		addr = "@" + name
	}
	var members []string
	for _, t := range a.GetTargets() {
		if active[strings.ToLower(t)] {
			members = append(members, t)
		}
	}
	return mailstore.Principal{
		Kind: mailstore.KindList, Name: aliasListPrefix + a.GetId(), Ref: a.GetId(),
		Emails: []string{addr}, Members: members,
	}
}

// errTooManyPages: a listing did not end within maxPages.
var errTooManyPages = fmt.Errorf("listing did not end within %d pages", maxPages)

// itemState is the backoff state of one principal.
type itemState struct {
	failures int
	class    string
	next     int64 // unix nanoseconds before which the item is skipped
}

// backoffs holds the per-item states.
type backoffs struct {
	mu    sync.Mutex
	items map[mailstore.Key]*itemState
}
