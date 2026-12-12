package rpc_test

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/gen/concord/core/v1/corev1connect"
	"github.com/meghrazchi/concord/internal/core/audit"
	"github.com/meghrazchi/concord/internal/core/idgen"
	inboxuc "github.com/meghrazchi/concord/internal/core/inbox"
	keysmemory "github.com/meghrazchi/concord/internal/core/keys/memory"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/core/resolver/static"
	"github.com/meghrazchi/concord/internal/core/rpc"
	"github.com/meghrazchi/concord/internal/core/store/memory"
	"github.com/meghrazchi/concord/internal/platform/clock"
	"github.com/meghrazchi/concord/internal/platform/reason"
	"github.com/meghrazchi/concord/internal/search"
	searchmemory "github.com/meghrazchi/concord/internal/search/memory"
)

var inboxToken = strings.Repeat("i", 40)

type inboxClients struct {
	tenant corev1connect.InboxServiceClient
	sync   corev1connect.InboxSyncServiceClient
	domain string
	index  *searchmemory.Index
	org    string
	// store holds the organization the tests purge.
	store *memory.Store
}

func newInboxServer(t *testing.T, scopes ...model.Scope) inboxClients {
	t.Helper()
	store := memory.New()
	clk := clock.NewManual(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	ids := idgen.New(clk)
	keyManager, err := keysmemory.New(nil)
	require.NoError(t, err)
	resolver := static.New()
	resolver.SetIP("hooks.acme.example", netip.MustParseAddr("93.184.216.34"))
	ctx := t.Context()
	org := model.OrgID(delivOrg)
	require.NoError(t, store.Stores().Organizations.CreateOrganization(ctx, model.Organization{
		ID: org, Slug: "acme", Name: "acme", TrustTier: model.TrustProbation, CreatedAt: clk.Now(),
	}))
	dom := model.Domain{ID: model.NewDomainID(model.UUID{9}), OrgID: org, Name: "acme.example", Status: model.DomainActive, CreatedAt: clk.Now()}
	require.NoError(t, store.Stores().Domains.CreateDomain(ctx, org, dom))
	index := searchmemory.New()
	svc, err := inboxuc.New(inboxuc.Deps{
		Inbox: store.Stores().Inbox, Domains: store.Stores().Domains, Organizations: store.Stores().Organizations, OrganizationPurge: store.Stores().OrganizationPurge, Tx: store, Idempotency: store.Stores().Idempotency, Keys: keyManager,
		Resolver: resolver, IDs: ids, Clock: clk, Audit: audit.NewRecorder(ids, clk), Search: index,
	})
	require.NoError(t, err)
	inboxAuth, err := rpc.NewServiceToken(rpc.InboxService, inboxToken)
	require.NoError(t, err)
	worker, err := rpc.NewServiceToken(rpc.WorkerService, workerToken)
	require.NoError(t, err)
	h := rpc.NewInboxHandler(svc, nil)
	mux := http.NewServeMux()
	require.NoError(t, rpc.Mount(mux, rpc.Services{
		Authenticator: identStubAuth{p: model.Principal{OrgID: org, CredentialID: "key_1", Scopes: scopes}},
		Delivery:      rpc.NewDeliveryHandler(&fakeDeliverer{}, nil), ServiceAuthenticator: worker,
		Inbox: h, InboxSync: h, InboxAuthenticator: inboxAuth,
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return inboxClients{
		tenant: corev1connect.NewInboxServiceClient(srv.Client(), srv.URL),
		sync:   corev1connect.NewInboxSyncServiceClient(srv.Client(), srv.URL),
		domain: string(dom.ID), index: index, org: string(org), store: store,
	}
}

func TestInboxMountRequiresAuthenticator(t *testing.T) {
	t.Parallel()
	err := rpc.Mount(http.NewServeMux(), rpc.Services{Authenticator: identStubAuth{}, InboxSync: rpc.NewInboxHandler(nil, nil)})
	require.Error(t, err)
}

func TestInboxServiceEndToEnd(t *testing.T) {
	t.Parallel()
	clients := newInboxServer(t, model.ScopeInboxRead, model.ScopeInboxWrite)
	ctx := t.Context()
	dom := clients.domain

	st, err := clients.tenant.UpdateInboundSettings(ctx, bearer("key", &corev1.UpdateInboundSettingsRequest{DomainId: dom, Enabled: true}))
	require.NoError(t, err)
	assert.True(t, st.Msg.GetSettings().GetEnabled())
	assert.Equal(t, "default", st.Msg.GetSettings().GetShard())
	got, err := clients.tenant.GetInboundSettings(ctx, bearer("key", &corev1.GetInboundSettingsRequest{DomainId: dom}))
	require.NoError(t, err)
	assert.NotNil(t, got.Msg.GetSettings().GetUpdateTime())

	mb, err := clients.tenant.CreateMailbox(ctx, bearer("key", &corev1.CreateMailboxRequest{DomainId: dom, LocalPart: "ana", IdempotencyKey: "m1"}))
	require.NoError(t, err)
	mbx := mb.Msg.GetMailbox()
	assert.Equal(t, "ana@acme.example", mbx.GetAddress())
	assert.Equal(t, corev1.MailboxStatus_MAILBOX_STATUS_PROVISIONING, mbx.GetStatus())
	_, err = clients.tenant.GetMailbox(ctx, bearer("key", &corev1.GetMailboxRequest{DomainId: dom, MailboxId: mbx.GetId()}))
	require.NoError(t, err)
	list, err := clients.tenant.ListMailboxes(ctx, bearer("key", &corev1.ListMailboxesRequest{DomainId: dom}))
	require.NoError(t, err)
	assert.Len(t, list.Msg.GetMailboxes(), 1)
	up, err := clients.tenant.UpdateMailbox(ctx, bearer("key", &corev1.UpdateMailboxRequest{DomainId: dom, MailboxId: mbx.GetId(), QuotaBytes: proto.Int64(1 << 30)}))
	require.NoError(t, err)
	assert.Equal(t, int64(1<<30), up.Msg.GetMailbox().GetQuotaBytes())
	assert.True(t, up.Msg.GetMailbox().GetActive(), "unset fields keep their value")

	alias, err := clients.tenant.CreateAlias(ctx, bearer("key", &corev1.CreateAliasRequest{DomainId: dom, LocalPart: "info", Targets: []string{"ana@acme.example"}}))
	require.NoError(t, err)
	assert.Equal(t, []string{"ana@acme.example"}, alias.Msg.GetAlias().GetTargets())
	als, err := clients.tenant.ListAliases(ctx, bearer("key", &corev1.ListAliasesRequest{DomainId: dom}))
	require.NoError(t, err)
	assert.Len(t, als.Msg.GetAliases(), 1)

	createdRoute, err := clients.tenant.CreateInboundRoute(ctx, bearer("key", &corev1.CreateInboundRouteRequest{
		DomainId: dom, MatchPattern: "reply+*", WebhookUrl: "https://hooks.acme.example/in", StripReplies: true,
	}))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(createdRoute.Msg.GetSigningSecret(), "whsec_"))
	route := createdRoute.Msg.GetRoute()
	gr, err := clients.tenant.GetInboundRoute(ctx, bearer("key", &corev1.GetInboundRouteRequest{DomainId: dom, RouteId: route.GetId()}))
	require.NoError(t, err)
	assert.Equal(t, "reply+*", gr.Msg.GetRoute().GetMatchPattern())
	lr, err := clients.tenant.ListInboundRoutes(ctx, bearer("key", &corev1.ListInboundRoutesRequest{DomainId: dom}))
	require.NoError(t, err)
	assert.Len(t, lr.Msg.GetRoutes(), 1)

	// The sync service with the inbox token.
	doms, err := clients.sync.ListInboundDomains(ctx, bearer(inboxToken, &corev1.ListInboundDomainsRequest{}))
	require.NoError(t, err)
	require.Len(t, doms.Msg.GetDomains(), 1)
	assert.Equal(t, delivOrg, doms.Msg.GetDomains()[0].GetOrgId())
	smb, err := clients.sync.ListDomainMailboxes(ctx, bearer(inboxToken, &corev1.ListDomainMailboxesRequest{OrgId: delivOrg, DomainId: dom}))
	require.NoError(t, err)
	require.Len(t, smb.Msg.GetMailboxes(), 1)
	sal, err := clients.sync.ListDomainAliases(ctx, bearer(inboxToken, &corev1.ListDomainAliasesRequest{OrgId: delivOrg, DomainId: dom}))
	require.NoError(t, err)
	assert.True(t, sal.Msg.GetHasRoutes())
	assert.Len(t, sal.Msg.GetAliases(), 1)
	rep, err := clients.sync.ReportMailboxStatus(ctx, bearer(inboxToken, &corev1.ReportMailboxStatusRequest{
		OrgId: delivOrg, MailboxId: mbx.GetId(), Status: corev1.MailboxStatus_MAILBOX_STATUS_ACTIVE,
		ObservedUpdateTime: smb.Msg.GetMailboxes()[0].GetUpdateTime(),
	}))
	require.NoError(t, err)
	assert.True(t, rep.Msg.GetApplied())
	_, err = clients.sync.ReportMailboxStatus(ctx, bearer(inboxToken, &corev1.ReportMailboxStatusRequest{
		OrgId: delivOrg, MailboxId: mbx.GetId(), Status: corev1.MailboxStatus_MAILBOX_STATUS_PROVISIONING,
		ObservedUpdateTime: timestamppb.Now(),
	}))
	requireReason(t, err, reason.InvalidArgument)
	res, err := clients.sync.ResolveRecipient(ctx, bearer(inboxToken, &corev1.ResolveRecipientRequest{Address: "reply+42@acme.example"}))
	require.NoError(t, err)
	assert.Equal(t, corev1.RecipientKind_RECIPIENT_KIND_ROUTE, res.Msg.GetKind())
	assert.Equal(t, createdRoute.Msg.GetSigningSecret(), res.Msg.GetRoute().GetSigningSecret())
	res, err = clients.sync.ResolveRecipient(ctx, bearer(inboxToken, &corev1.ResolveRecipientRequest{Address: "ana@acme.example"}))
	require.NoError(t, err)
	assert.Equal(t, corev1.RecipientKind_RECIPIENT_KIND_MAILBOX, res.Msg.GetKind())
	assert.Equal(t, mbx.GetId(), res.Msg.GetMailboxId())
	res, err = clients.sync.ResolveRecipient(ctx, bearer(inboxToken, &corev1.ResolveRecipientRequest{Address: "info@acme.example"}))
	require.NoError(t, err)
	assert.Equal(t, corev1.RecipientKind_RECIPIENT_KIND_ALIAS, res.Msg.GetKind())
	assert.Equal(t, []string{mbx.GetId()}, res.Msg.GetAliasMailboxIds(), "an alias names the mailboxes it delivers to")
	assert.Empty(t, res.Msg.GetMailboxId())
	res, err = clients.sync.ResolveRecipient(ctx, bearer(inboxToken, &corev1.ResolveRecipientRequest{Address: "nobody@acme.example"}))
	require.NoError(t, err)
	assert.Equal(t, corev1.RecipientKind_RECIPIENT_KIND_UNKNOWN, res.Msg.GetKind())
	assert.Nil(t, res.Msg.GetRoute())

	mbGot, err := clients.tenant.GetMailbox(ctx, bearer("key", &corev1.GetMailboxRequest{DomainId: dom, MailboxId: mbx.GetId()}))
	require.NoError(t, err)
	assert.Equal(t, corev1.MailboxStatus_MAILBOX_STATUS_ACTIVE, mbGot.Msg.GetMailbox().GetStatus())

	_, err = clients.tenant.DeleteInboundRoute(ctx, bearer("key", &corev1.DeleteInboundRouteRequest{DomainId: dom, RouteId: route.GetId()}))
	require.NoError(t, err)
	_, err = clients.tenant.DeleteAlias(ctx, bearer("key", &corev1.DeleteAliasRequest{DomainId: dom, AliasId: alias.Msg.GetAlias().GetId()}))
	require.NoError(t, err)
	_, err = clients.tenant.DeleteMailbox(ctx, bearer("key", &corev1.DeleteMailboxRequest{DomainId: dom, MailboxId: mbx.GetId()}))
	require.NoError(t, err)
	_, err = clients.tenant.GetMailbox(ctx, bearer("key", &corev1.GetMailboxRequest{DomainId: dom, MailboxId: mbx.GetId()}))
	requireReason(t, err, reason.NotFound)
}

func TestInboxSyncRefusesOtherCredentials(t *testing.T) {
	t.Parallel()
	clients := newInboxServer(t, model.AllScopes()...)
	ctx := t.Context()
	for name, token := range map[string]string{"tenant key": "key", "worker token": workerToken, "none": ""} {
		_, err := clients.sync.ListInboundDomains(ctx, bearer(token, &corev1.ListInboundDomainsRequest{}))
		requireReason(t, err, reason.Unauthenticated)
		_, err = clients.sync.ResolveRecipient(ctx, bearer(token, &corev1.ResolveRecipientRequest{Address: "a@acme.example"}))
		requireReason(t, err, reason.Unauthenticated)
		_, err = clients.sync.ListDomainMailboxes(ctx, bearer(token, &corev1.ListDomainMailboxesRequest{}))
		require.Error(t, err, name)
		_, err = clients.sync.ListDomainAliases(ctx, bearer(token, &corev1.ListDomainAliasesRequest{}))
		require.Error(t, err, name)
		_, err = clients.sync.ReportMailboxStatus(ctx, bearer(token, &corev1.ReportMailboxStatusRequest{}))
		require.Error(t, err, name)
	}
	// Another service principal reaching the handler is refused.
	h := rpc.NewInboxHandler(nil, nil)
	wctx := rpc.WithServicePrincipal(ctx, rpc.ServicePrincipal{Name: rpc.WorkerService})
	_, err := h.ResolveRecipient(wctx, connect.NewRequest(&corev1.ResolveRecipientRequest{}))
	requireReason(t, err, reason.UnauthorizedScope)
}

func TestInboxServiceRequiresScopes(t *testing.T) {
	t.Parallel()
	clients := newInboxServer(t, model.ScopeSendTx)
	ctx := t.Context()
	dom := clients.domain
	calls := map[string]func() error{
		"get settings": func() error {
			_, err := clients.tenant.GetInboundSettings(ctx, bearer("key", &corev1.GetInboundSettingsRequest{DomainId: dom}))
			return err
		},
		"update settings": func() error {
			_, err := clients.tenant.UpdateInboundSettings(ctx, bearer("key", &corev1.UpdateInboundSettingsRequest{DomainId: dom}))
			return err
		},
		"create mailbox": func() error {
			_, err := clients.tenant.CreateMailbox(ctx, bearer("key", &corev1.CreateMailboxRequest{DomainId: dom}))
			return err
		},
		"get mailbox": func() error {
			_, err := clients.tenant.GetMailbox(ctx, bearer("key", &corev1.GetMailboxRequest{DomainId: dom}))
			return err
		},
		"list mailboxes": func() error {
			_, err := clients.tenant.ListMailboxes(ctx, bearer("key", &corev1.ListMailboxesRequest{DomainId: dom}))
			return err
		},
		"update mailbox": func() error {
			_, err := clients.tenant.UpdateMailbox(ctx, bearer("key", &corev1.UpdateMailboxRequest{DomainId: dom}))
			return err
		},
		"delete mailbox": func() error {
			_, err := clients.tenant.DeleteMailbox(ctx, bearer("key", &corev1.DeleteMailboxRequest{DomainId: dom}))
			return err
		},
		"create alias": func() error {
			_, err := clients.tenant.CreateAlias(ctx, bearer("key", &corev1.CreateAliasRequest{DomainId: dom}))
			return err
		},
		"list aliases": func() error {
			_, err := clients.tenant.ListAliases(ctx, bearer("key", &corev1.ListAliasesRequest{DomainId: dom}))
			return err
		},
		"delete alias": func() error {
			_, err := clients.tenant.DeleteAlias(ctx, bearer("key", &corev1.DeleteAliasRequest{DomainId: dom}))
			return err
		},
		"create route": func() error {
			_, err := clients.tenant.CreateInboundRoute(ctx, bearer("key", &corev1.CreateInboundRouteRequest{DomainId: dom}))
			return err
		},
		"get route": func() error {
			_, err := clients.tenant.GetInboundRoute(ctx, bearer("key", &corev1.GetInboundRouteRequest{DomainId: dom}))
			return err
		},
		"list routes": func() error {
			_, err := clients.tenant.ListInboundRoutes(ctx, bearer("key", &corev1.ListInboundRoutesRequest{DomainId: dom}))
			return err
		},
		"delete route": func() error {
			_, err := clients.tenant.DeleteInboundRoute(ctx, bearer("key", &corev1.DeleteInboundRouteRequest{DomainId: dom}))
			return err
		},
	}
	for name, call := range calls {
		err := call()
		require.Error(t, err, name)
		got, _, _ := reason.FromError(err)
		assert.Equal(t, reason.UnauthorizedScope, got, name)
	}
}

func TestInboxServiceErrors(t *testing.T) {
	t.Parallel()
	clients := newInboxServer(t, model.ScopeInboxRead, model.ScopeInboxWrite)
	ctx := t.Context()
	dom := clients.domain
	bad := "dom_bad"
	errs := make([]error, 0, 17)
	_, err := clients.tenant.GetInboundSettings(ctx, bearer("key", &corev1.GetInboundSettingsRequest{DomainId: bad}))
	errs = append(errs, err)
	_, err = clients.tenant.UpdateInboundSettings(ctx, bearer("key", &corev1.UpdateInboundSettingsRequest{DomainId: bad}))
	errs = append(errs, err)
	_, err = clients.tenant.CreateMailbox(ctx, bearer("key", &corev1.CreateMailboxRequest{DomainId: dom, LocalPart: "a"}))
	errs = append(errs, err)
	_, err = clients.tenant.GetMailbox(ctx, bearer("key", &corev1.GetMailboxRequest{DomainId: dom, MailboxId: "x"}))
	errs = append(errs, err)
	_, err = clients.tenant.ListMailboxes(ctx, bearer("key", &corev1.ListMailboxesRequest{DomainId: bad}))
	errs = append(errs, err)
	_, err = clients.tenant.UpdateMailbox(ctx, bearer("key", &corev1.UpdateMailboxRequest{DomainId: dom, MailboxId: "x"}))
	errs = append(errs, err)
	_, err = clients.tenant.DeleteMailbox(ctx, bearer("key", &corev1.DeleteMailboxRequest{DomainId: dom, MailboxId: "x"}))
	errs = append(errs, err)
	_, err = clients.tenant.CreateAlias(ctx, bearer("key", &corev1.CreateAliasRequest{DomainId: dom, LocalPart: "a"}))
	errs = append(errs, err)
	_, err = clients.tenant.ListAliases(ctx, bearer("key", &corev1.ListAliasesRequest{DomainId: bad}))
	errs = append(errs, err)
	_, err = clients.tenant.DeleteAlias(ctx, bearer("key", &corev1.DeleteAliasRequest{DomainId: dom, AliasId: "x"}))
	errs = append(errs, err)
	_, err = clients.tenant.CreateInboundRoute(ctx, bearer("key", &corev1.CreateInboundRouteRequest{DomainId: dom, MatchPattern: "**"}))
	errs = append(errs, err)
	_, err = clients.tenant.GetInboundRoute(ctx, bearer("key", &corev1.GetInboundRouteRequest{DomainId: dom, RouteId: "x"}))
	errs = append(errs, err)
	_, err = clients.tenant.ListInboundRoutes(ctx, bearer("key", &corev1.ListInboundRoutesRequest{DomainId: bad}))
	errs = append(errs, err)
	_, err = clients.tenant.DeleteInboundRoute(ctx, bearer("key", &corev1.DeleteInboundRouteRequest{DomainId: dom, RouteId: "x"}))
	errs = append(errs, err)
	_, err = clients.sync.ListInboundDomains(ctx, bearer(inboxToken, &corev1.ListInboundDomainsRequest{Shard: "BAD"}))
	errs = append(errs, err)
	_, err = clients.sync.ListDomainMailboxes(ctx, bearer(inboxToken, &corev1.ListDomainMailboxesRequest{OrgId: "x"}))
	errs = append(errs, err)
	_, err = clients.sync.ListDomainAliases(ctx, bearer(inboxToken, &corev1.ListDomainAliasesRequest{OrgId: "x"}))
	errs = append(errs, err)
	for i, err := range errs {
		requireReason(t, err, reason.InvalidArgument)
		_ = i
	}
}

func TestSearchMailEndToEnd(t *testing.T) {
	t.Parallel()
	clients := newInboxServer(t, model.ScopeInboxRead, model.ScopeInboxWrite, model.ScopeMailSearch)
	ctx := t.Context()
	dom := clients.domain
	_, err := clients.tenant.UpdateInboundSettings(ctx, bearer("key", &corev1.UpdateInboundSettingsRequest{DomainId: dom, Enabled: true}))
	require.NoError(t, err)
	mb, err := clients.tenant.CreateMailbox(ctx, bearer("key", &corev1.CreateMailboxRequest{DomainId: dom, LocalPart: "ana"}))
	require.NoError(t, err)
	mailboxID := mb.Msg.GetMailbox().GetId()
	require.NoError(t, clients.index.Upsert(ctx, []search.Document{
		{
			Ref: search.Ref{OrgID: clients.org, MailboxID: mailboxID, MessageID: "m1"}, Folder: "inbox",
			From: search.Address{Address: "bo@sender.example"}, Subject: "hello world", Text: "secret body",
			ReceivedAt: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
		},
		{
			Ref: search.Ref{OrgID: "org_other", MailboxID: "mbx_other", MessageID: "m2"}, Folder: "inbox",
			From: search.Address{Address: "bo@sender.example"}, Subject: "hello world", ReceivedAt: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
		},
	}))

	res, err := clients.tenant.SearchMail(ctx, bearer("key", &corev1.SearchMailRequest{Query: "hello"}))
	require.NoError(t, err)
	require.Len(t, res.Msg.GetHits(), 1, "only this organization's message")
	hit := res.Msg.GetHits()[0]
	assert.Equal(t, mailboxID, hit.GetMailboxId())
	assert.Equal(t, "hello world", hit.GetSubject())
	assert.Equal(t, "bo@sender.example", hit.GetFromAddress())
	assert.Equal(t, int32(1), res.Msg.GetEstimatedTotal())
	assert.Empty(t, res.Msg.GetPage().GetNextPageToken())

	_, err = clients.tenant.SearchMail(ctx, bearer("key", &corev1.SearchMailRequest{Query: "nosuchfield:x"}))
	requireReason(t, err, reason.InvalidArgument)
}

func TestSearchMailNeedsItsScope(t *testing.T) {
	t.Parallel()
	clients := newInboxServer(t, model.ScopeInboxRead)
	_, err := clients.tenant.SearchMail(t.Context(), bearer("key", &corev1.SearchMailRequest{}))
	requireReason(t, err, reason.UnauthorizedScope)
}
