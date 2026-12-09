package tools_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/platform/reason"
)

func TestInvokeInboxListMailboxes(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	res := testEnv.invoke(t, "inbox.list_mailboxes", `{"domain":"example.com","limit":1}`)
	require.False(t, res.IsError, res.Fix)
	out := asMap(t, res.Content)
	assert.Equal(t, "dom_a", out["domain_id"])
	assert.Equal(t, "1", out["next_cursor"])
	mbx := out["mailboxes"].([]any)
	require.Len(t, mbx, 1)
	mailbox := mbx[0].(map[string]any)
	assert.Equal(t, "bo@example.com", mailbox["address"])
	assert.Equal(t, "failed", mailbox["status"])
	assert.Equal(t, "rejected", mailbox["status_reason"])
	assert.NotContains(t, mailbox, "owner_user_id", "unset fields are omitted")

	res = testEnv.invoke(t, "inbox.list_mailboxes", `{"domain":"dom_a","cursor":"1"}`)
	require.False(t, res.IsError, res.Fix)
	out = asMap(t, res.Content)
	assert.NotContains(t, out, "next_cursor", "the last page has no cursor")
	mailbox = out["mailboxes"].([]any)[0].(map[string]any)
	assert.Equal(t, "active", mailbox["status"])
	assert.Equal(t, "usr_test", mailbox["owner_user_id"])
	assert.NotContains(t, mailbox, "status_reason")
}

func TestInvokeInboxListAliasesAndRoutes(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	res := testEnv.invoke(t, "inbox.list_aliases", `{"domain":"dom_a"}`)
	require.False(t, res.IsError, res.Fix)
	aliases := asMap(t, res.Content)["aliases"].([]any)
	require.Len(t, aliases, 1)
	a := aliases[0].(map[string]any)
	assert.Equal(t, true, a["catch_all"])
	assert.Equal(t, []any{"ana@example.com"}, a["targets"])

	res = testEnv.invoke(t, "inbox.list_inbound_routes", `{"domain":"dom_a"}`)
	require.False(t, res.IsError, res.Fix)
	routes := asMap(t, res.Content)["routes"].([]any)
	require.Len(t, routes, 1)
	r := routes[0].(map[string]any)
	assert.Equal(t, "reply+*", r["match_pattern"])
	assert.Equal(t, true, r["strip_replies"])
	assert.NotContains(t, r, "signing_secret")

	res = testEnv.invoke(t, "inbox.list_aliases", `{"domain":"example.org"}`)
	require.False(t, res.IsError, res.Fix)
	assert.Empty(t, asMap(t, res.Content)["aliases"], "an empty list is [] not null")

	res = testEnv.invoke(t, "inbox.list_inbound_routes", `{"domain":"dom_a","limit":101}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.InvalidArgument, res.Reason)

	res = testEnv.invoke(t, "inbox.list_inbound_routes", `{"domain":"dom_a","cursor":"x"}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.InvalidArgument, res.Reason)
}

func TestInvokeInboxCreateMailbox(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	res := testEnv.invoke(t, "inbox.create_mailbox", `{"domain":"example.com","local_part":"Carla","quota_bytes":2097152}`)
	require.False(t, res.IsError, res.Fix)
	m := asMap(t, res.Content)["mailbox"].(map[string]any)
	assert.Equal(t, "carla@example.com", m["address"])
	assert.Equal(t, "provisioning", m["status"])
	writes := testEnv.fake.InboxWrites()
	require.Len(t, writes, 1)
	req := writes[0].(*corev1.CreateMailboxRequest)
	assert.Equal(t, "dom_a", req.GetDomainId())
	assert.Equal(t, int64(2<<20), req.GetQuotaBytes())
	assert.Regexp(t, `^mbx-[0-9a-f]{32}$`, req.GetIdempotencyKey(), "a key is generated")

	res = testEnv.invoke(t, "inbox.create_mailbox", `{"domain":"dom_a","local_part":"dan","idempotency_key":"k-1"}`)
	require.False(t, res.IsError, res.Fix)
	assert.Equal(t, "k-1", testEnv.fake.InboxWrites()[1].(*corev1.CreateMailboxRequest).GetIdempotencyKey())

	res = testEnv.invoke(t, "inbox.create_mailbox", `{"domain":"dom_a","local_part":"ana"}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.AlreadyExists, res.Reason)

	res = testEnv.invoke(t, "inbox.create_mailbox", `{"domain":"dom_b","local_part":"ana"}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.InvalidArgument, res.Reason, "inbound mail is not enabled")

	for _, bad := range []string{
		`{"domain":"dom_a","local_part":"a b"}`,
		`{"domain":"dom_a","local_part":"a","quota_bytes":1}`,
		`{"domain":"dom_a"}`,
		`{"domain":"dom_a","local_part":"a","password":"x"}`,
	} {
		res = testEnv.invoke(t, "inbox.create_mailbox", bad)
		require.True(t, res.IsError, bad)
		assert.Equal(t, reason.InvalidArgument, res.Reason, bad)
	}
	assert.Len(t, testEnv.fake.InboxWrites(), 2)
}

func TestInvokeInboxCreateAlias(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	res := testEnv.invoke(t, "inbox.create_alias", `{"domain":"dom_a","local_part":"sales","targets":["ana@example.com","bo@example.com"]}`)
	require.False(t, res.IsError, res.Fix)
	a := asMap(t, res.Content)["alias"].(map[string]any)
	assert.Equal(t, "sales@example.com", a["address"])
	assert.Equal(t, false, a["catch_all"])
	assert.Equal(t, []any{"ana@example.com", "bo@example.com"}, a["targets"])
	req := testEnv.fake.InboxWrites()[0].(*corev1.CreateAliasRequest)
	assert.Regexp(t, `^als-[0-9a-f]{32}$`, req.GetIdempotencyKey())

	res = testEnv.invoke(t, "inbox.create_alias", `{"domain":"dom_a","local_part":"*","targets":["ana@example.com"]}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.InvalidArgument, res.Reason)
	assert.Contains(t, res.Fix, "CONFIRMATION_REQUIRED")
	assert.Contains(t, res.Fix, "catch-all")
	assert.Len(t, testEnv.fake.InboxWrites(), 1, "no catch-all without confirmation")

	res = testEnv.invoke(t, "inbox.create_alias", `{"domain":"dom_a","local_part":"*","targets":["ana@example.com"],"confirm":true}`)
	require.True(t, res.IsError)
	assert.Equal(t, reason.AlreadyExists, res.Reason, "the seeded catch-all exists")
	assert.Len(t, testEnv.fake.InboxWrites(), 1)

	many := `["a@example.com","b@example.com","c@example.com","d@example.com","e@example.com","f@example.com","g@example.com",` +
		`"h@example.com","i@example.com","j@example.com","k@example.com","l@example.com","m@example.com","n@example.com",` +
		`"o@example.com","p@example.com","q@example.com","r@example.com","s@example.com","t@example.com","u@example.com"]`
	for _, bad := range []string{
		`{"domain":"dom_a","local_part":"x","targets":[]}`,
		`{"domain":"dom_a","local_part":"x","targets":` + many + `}`,
		`{"domain":"dom_a","local_part":"x*","targets":["ana@example.com"]}`,
	} {
		res = testEnv.invoke(t, "inbox.create_alias", bad)
		require.True(t, res.IsError, bad)
		assert.Equal(t, reason.InvalidArgument, res.Reason, bad)
	}
}

func TestInboxToolScopes(t *testing.T) {
	t.Parallel()
	readOnly := newEnv(t, nil, "inbox:read", "dns:read", "audit:write")
	res := readOnly.invoke(t, "inbox.list_mailboxes", `{"domain":"dom_a"}`)
	require.False(t, res.IsError, res.Fix)
	for _, call := range [][2]string{
		{"inbox.create_mailbox", `{"domain":"dom_a","local_part":"x"}`},
		{"inbox.create_alias", `{"domain":"dom_a","local_part":"x","targets":["ana@example.com"]}`},
	} {
		res = readOnly.invoke(t, call[0], call[1])
		require.True(t, res.IsError, call[0])
		assert.Equal(t, reason.UnauthorizedScope, res.Reason, call[0])
	}
	assert.Empty(t, readOnly.fake.InboxWrites())

	none := newEnv(t, nil, "dns:read", "audit:write")
	for _, name := range []string{"inbox.list_mailboxes", "inbox.list_aliases", "inbox.list_inbound_routes"} {
		res = none.invoke(t, name, `{"domain":"dom_a"}`)
		require.True(t, res.IsError, name)
		assert.Equal(t, reason.UnauthorizedScope, res.Reason, name)
	}
}

func TestInboxToolErrors(t *testing.T) {
	t.Parallel()
	testEnv := newEnv(t, nil)
	for name, input := range map[string]string{
		"inbox.list_mailboxes":      `{"domain":"unknown.example"}`,
		"inbox.list_aliases":        `{"domain":"unknown.example"}`,
		"inbox.list_inbound_routes": `{"domain":"unknown.example"}`,
		"inbox.create_mailbox":      `{"domain":"unknown.example","local_part":"x"}`,
		"inbox.create_alias":        `{"domain":"unknown.example","local_part":"x","targets":["ana@example.com"]}`,
	} {
		res := testEnv.invoke(t, name, input)
		require.True(t, res.IsError, name)
		assert.Equal(t, reason.NotFound, res.Reason, "%s: an unknown domain name is not found", name)
	}
	for _, name := range []string{"inbox.list_mailboxes", "inbox.list_aliases"} {
		res := testEnv.invoke(t, name, `{"domain":"dom_a","cursor":"x"}`)
		require.True(t, res.IsError, name)
		assert.Equal(t, reason.InvalidArgument, res.Reason, "%s: the core's error is returned", name)
	}
	assert.Empty(t, testEnv.fake.InboxWrites())
}
