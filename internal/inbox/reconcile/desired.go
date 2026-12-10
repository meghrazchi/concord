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
	// appPasswords are the hashes of each mailbox's active app passwords,
	// by mailbox ID. They are secrets: never logged.
	appPasswords map[string][]*corev1.AppPasswordHash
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
	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(r.concurrency)
	for i, d := range domains {
		group.Go(func() error {
			st, err := r.fetchDomain(gctx, d)
			if err != nil {
				return err
			}
			states[i] = st
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, fmt.Errorf("read desired state: %w", err)
	}
	return states, nil
}

func (r *Reconciler) fetchDomain(ctx context.Context, domain *corev1.InboundDomain) (domainState, error) {
	state := domainState{domain: domain}
	token := ""
	for range maxPages {
		resp, err := r.sync.ListDomainMailboxes(ctx, connect.NewRequest(&corev1.ListDomainMailboxesRequest{
			OrgId: domain.GetOrgId(), DomainId: domain.GetDomainId(), Page: &corev1.PageRequest{PageSize: pageSize, PageToken: token},
		}))
		if err != nil {
			return state, &fetchError{op: "list_mailboxes", err: err}
		}
		state.mailboxes = append(state.mailboxes, resp.Msg.GetMailboxes()...)
		for _, entry := range resp.Msg.GetAppPasswords() {
			if state.appPasswords == nil {
				state.appPasswords = map[string][]*corev1.AppPasswordHash{}
			}
			state.appPasswords[entry.GetMailboxId()] = entry.GetHashes()
		}
		if token = resp.Msg.GetPage().GetNextPageToken(); token == "" {
			break
		}
	}
	if token != "" {
		return state, &fetchError{op: "list_mailboxes", err: errTooManyPages}
	}
	for range maxPages {
		resp, err := r.sync.ListDomainAliases(ctx, connect.NewRequest(&corev1.ListDomainAliasesRequest{
			OrgId: domain.GetOrgId(), DomainId: domain.GetDomainId(), Page: &corev1.PageRequest{PageSize: pageSize, PageToken: token},
		}))
		if err != nil {
			return state, &fetchError{op: "list_aliases", err: err}
		}
		state.aliases = append(state.aliases, resp.Msg.GetAliases()...)
		state.hasRoutes = state.hasRoutes || resp.Msg.GetHasRoutes()
		if token = resp.Msg.GetPage().GetNextPageToken(); token == "" {
			break
		}
	}
	if token != "" {
		return state, &fetchError{op: "list_aliases", err: errTooManyPages}
	}
	return state, nil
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
//     its quota and, as its secrets, the hashes of its active app
//     passwords (a revoked one is simply absent, so the next pass removes
//     it from the server). An inactive mailbox keeps its account and data
//     but cannot log in and receives nothing (no addresses, no secrets);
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
	for _, state := range states {
		name := strings.ToLower(state.domain.GetName())
		out.add(mailstore.Principal{Kind: mailstore.KindDomain, Name: name, Ref: state.domain.GetDomainId()})
		for _, m := range state.mailboxes {
			p := mailstore.Principal{
				Kind: mailstore.KindAccount, Name: m.GetAddress(), Ref: m.GetId(), OrgID: state.domain.GetOrgId(),
				QuotaBytes: m.GetQuotaBytes(), Login: m.GetActive(),
			}
			if m.GetActive() {
				p.Emails = []string{m.GetAddress()}
				p.Secrets = appPasswordSecrets(state.appPasswords[m.GetId()])
			}
			out.add(p)
			out.mailboxes[p.Key()] = mailboxRef{orgID: state.domain.GetOrgId(), mbx: m}
		}
		catchAll := false
		for _, a := range state.aliases {
			p := aliasList(a, name, active)
			catchAll = catchAll || a.GetLocalPart() == "*"
			out.add(p)
		}
		if state.hasRoutes && !catchAll {
			out.add(mailstore.Principal{
				Kind: mailstore.KindList, Name: routesListPrefix + name, Ref: state.domain.GetDomainId(),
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

// appPasswordSecretPrefix marks a server secret as an app password
// (Stalwart: "$app$<name>$<hash>"; the name is the app password ID, which
// has no "$").
const appPasswordSecretPrefix = "$app$"

// appPasswordSecrets converts app password hashes to the server's secrets.
func appPasswordSecrets(hashes []*corev1.AppPasswordHash) []string {
	secrets := make([]string, 0, len(hashes))
	for _, h := range hashes {
		if h.GetId() == "" || h.GetSecretHash() == "" {
			continue
		}
		secrets = append(secrets, appPasswordSecretPrefix+h.GetId()+"$"+h.GetSecretHash())
	}
	return secrets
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
func aliasList(alias *corev1.Alias, name string, active map[string]bool) mailstore.Principal {
	addr := alias.GetAddress()
	if alias.GetLocalPart() == "*" {
		addr = "@" + name
	}
	var members []string
	for _, t := range alias.GetTargets() {
		if active[strings.ToLower(t)] {
			members = append(members, t)
		}
	}
	return mailstore.Principal{
		Kind: mailstore.KindList, Name: aliasListPrefix + alias.GetId(), Ref: alias.GetId(),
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
