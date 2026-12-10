package inbox_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/meghrazchi/concord/internal/core/inbox"
	"github.com/meghrazchi/concord/internal/core/model"
	"github.com/meghrazchi/concord/internal/search"
)

// indexMessage indexes one message with the given subject into a mailbox.
func (f *fixture) indexMessage(org model.OrgID, mailbox inbox.MailboxView, messageID, subject string, receivedAt time.Time) {
	f.t.Helper()
	err := f.index.Upsert(f.t.Context(), []search.Document{{
		Ref:     search.Ref{OrgID: string(org), MailboxID: string(mailbox.ID), MessageID: messageID},
		Folder:  "inbox",
		From:    search.Address{Name: "Ana", Address: "ana@sender.example"},
		Subject: subject, Text: "the body text", ReceivedAt: receivedAt, SizeBytes: 100,
	}})
	require.NoError(f.t, err)
}

// searchFixture has one mailbox per organization, both holding a message
// with the subject "quarterly plan".
type searchFixture struct {
	*fixture
	mailboxA, mailboxB inbox.MailboxView
}

func newSearchFixture(t *testing.T) *searchFixture {
	t.Helper()
	base := newFixture(t)
	base.enable(base.adminA, base.domA)
	base.enable(base.adminB, base.domB)
	found := &searchFixture{
		fixture:  base,
		mailboxA: base.mailbox(base.adminA, base.domA, "ana"),
		mailboxB: base.mailbox(base.adminB, base.domB, "bo"),
	}
	base.indexMessage(base.orgA, found.mailboxA, "msg-a", "quarterly plan of acme", epoch)
	base.indexMessage(base.orgB, found.mailboxB, "msg-b", "quarterly plan of globex", epoch)
	return found
}

func subjects(result inbox.MailSearchResult) []string {
	out := make([]string, len(result.Hits))
	for i := range result.Hits {
		out[i] = result.Hits[i].Subject
	}
	return out
}

func TestSearchMailIsolatesOrganizations(t *testing.T) {
	t.Parallel()
	fixture := newSearchFixture(t)
	for name, tc := range map[string]struct {
		principal model.Principal
		want      string
	}{
		"org A": {fixture.adminA, "quarterly plan of acme"},
		"org B": {fixture.adminB, "quarterly plan of globex"},
	} {
		result, err := fixture.svc.SearchMail(t.Context(), tc.principal, inbox.MailSearchInput{Query: "quarterly"})
		require.NoError(t, err, name)
		assert.Equal(t, []string{tc.want}, subjects(result), name)
	}

	// A query naming the other organization's data finds nothing: the scope
	// is the principal's, and the query language cannot name a mailbox.
	result, err := fixture.svc.SearchMail(t.Context(), fixture.adminA, inbox.MailSearchInput{Query: "globex"})
	require.NoError(t, err)
	assert.Empty(t, result.Hits)
	_, err = fixture.svc.SearchMail(t.Context(), fixture.adminA, inbox.MailSearchInput{Query: "mailbox_id:" + string(fixture.mailboxB.ID)})
	require.ErrorIs(t, err, model.ErrInvalid)
	_, err = fixture.svc.SearchMail(t.Context(), fixture.adminA, inbox.MailSearchInput{Query: "org_id:" + string(fixture.orgB)})
	require.ErrorIs(t, err, model.ErrInvalid)
}

func TestSearchMailCursorBelongsToOneOrganizationAndQuery(t *testing.T) {
	t.Parallel()
	fixture := newSearchFixture(t)
	for i := range 3 {
		fixture.indexMessage(fixture.orgA, fixture.mailboxA, fmt.Sprintf("more-%d", i), "quarterly numbers", epoch.Add(time.Duration(i+1)*time.Minute))
	}
	first, err := fixture.svc.SearchMail(t.Context(), fixture.adminA, inbox.MailSearchInput{Query: "quarterly", Page: model.PageRequest{Size: 2}})
	require.NoError(t, err)
	require.NotEmpty(t, first.NextCursor)

	otherQuery := inbox.MailSearchInput{Query: "numbers", Page: model.PageRequest{Size: 2, Cursor: first.NextCursor}}
	_, err = fixture.svc.SearchMail(t.Context(), fixture.adminA, otherQuery)
	require.ErrorIs(t, err, model.ErrInvalid, "a cursor is only valid for the same query")

	fixture.indexMessage(fixture.orgB, fixture.mailboxB, "more-b", "quarterly numbers", epoch)
	replay := inbox.MailSearchInput{Query: "quarterly", Page: model.PageRequest{Size: 2, Cursor: first.NextCursor}}
	_, err = fixture.svc.SearchMail(t.Context(), fixture.adminB, replay)
	require.ErrorIs(t, err, model.ErrInvalid, "a cursor is only valid for the same organization")
}

func TestSearchMailPaginationRoundTrip(t *testing.T) {
	t.Parallel()
	fixture := newSearchFixture(t)
	for i := range 4 {
		fixture.indexMessage(fixture.orgA, fixture.mailboxA, fmt.Sprintf("more-%d", i), fmt.Sprintf("quarterly report %d", i), epoch.Add(time.Duration(i+1)*time.Minute))
	}
	input := inbox.MailSearchInput{Query: "quarterly", Page: model.PageRequest{Size: 2}}
	var seen []string
	pages := 0
	for {
		result, err := fixture.svc.SearchMail(t.Context(), fixture.adminA, input)
		require.NoError(t, err)
		seen = append(seen, subjects(result)...)
		pages++
		if result.NextCursor == "" {
			break
		}
		input.Page.Cursor = result.NextCursor
	}
	assert.Equal(t, 3, pages)
	assert.Equal(t, []string{
		"quarterly report 3", "quarterly report 2", "quarterly report 1", "quarterly report 0", "quarterly plan of acme",
	}, seen, "every message once, newest first")
}

func TestSearchMailRejectsBadInput(t *testing.T) {
	t.Parallel()
	fixture := newSearchFixture(t)
	for name, in := range map[string]inbox.MailSearchInput{
		"unknown field":    {Query: "foo:bar"},
		"unbalanced paren": {Query: "(a OR b"},
		"too long":         {Query: string(make([]byte, 2000))},
		"garbage cursor":   {Query: "a", Page: model.PageRequest{Cursor: "!!"}},
	} {
		_, err := fixture.svc.SearchMail(t.Context(), fixture.adminA, in)
		require.ErrorIs(t, err, model.ErrInvalid, name)
	}
	_, err := fixture.svc.SearchMail(t.Context(), fixture.adminA, inbox.MailSearchInput{Query: "foo:bar"})
	var invalid *model.ValidationError
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, "query", invalid.Field)
	assert.Contains(t, invalid.Reason, "foo", "the error names the problem")
}

func TestSearchMailChecksScopeAndAvailability(t *testing.T) {
	t.Parallel()
	fixture := newSearchFixture(t)
	ctx := t.Context()

	noScope := fixture.adminA
	noScope.Scopes = []model.Scope{model.ScopeInboxRead}
	_, err := fixture.svc.SearchMail(ctx, noScope, inbox.MailSearchInput{})
	require.ErrorIs(t, err, model.ErrPermissionDenied)
	_, err = fixture.svc.SearchMail(ctx, model.Principal{}, inbox.MailSearchInput{})
	require.ErrorIs(t, err, model.ErrUnauthenticated)

	_, err = fixture.withSearch(nil).SearchMail(ctx, fixture.adminA, inbox.MailSearchInput{})
	require.ErrorIs(t, err, model.ErrUnavailable)
}

func TestSearchMailReadsOnlyReadableMailboxes(t *testing.T) {
	t.Parallel()
	fixture := newSearchFixture(t)
	ctx := t.Context()
	fixture.enable(fixture.adminA, fixture.domA2)
	other := fixture.mailbox(fixture.adminA, fixture.domA2, "ticket")
	fixture.indexMessage(fixture.orgA, other, "msg-t", "quarterly tickets", epoch)
	owner := string(model.NewUserID(fixture.uuid()))
	_, err := fixture.svc.UpdateMailbox(ctx, fixture.adminA, inbox.UpdateMailboxInput{
		DomainID: string(fixture.domA.ID), MailboxID: string(fixture.mailboxA.ID), OwnerUserID: &owner,
	})
	require.NoError(t, err)

	all, err := fixture.svc.SearchMail(ctx, fixture.adminA, inbox.MailSearchInput{Query: "quarterly"})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"quarterly plan of acme", "quarterly tickets"}, subjects(all))

	bound := fixture.adminA
	bound.DomainID = fixture.domA2.ID
	result, err := fixture.svc.SearchMail(ctx, bound, inbox.MailSearchInput{Query: "quarterly"})
	require.NoError(t, err)
	assert.Equal(t, []string{"quarterly tickets"}, subjects(result), "a domain-bound credential reads its domain")

	user := fixture.adminA
	user.UserID = model.UserID(owner)
	result, err = fixture.svc.SearchMail(ctx, user, inbox.MailSearchInput{Query: "quarterly"})
	require.NoError(t, err)
	assert.Equal(t, []string{"quarterly plan of acme"}, subjects(result), "an OAuth user reads the mailboxes they own")

	inactive := false
	_, err = fixture.svc.UpdateMailbox(ctx, fixture.adminA, inbox.UpdateMailboxInput{
		DomainID: string(fixture.domA2.ID), MailboxID: string(other.ID), Active: &inactive,
	})
	require.NoError(t, err)
	result, err = fixture.svc.SearchMail(ctx, bound, inbox.MailSearchInput{Query: "quarterly"})
	require.NoError(t, err)
	assert.Empty(t, result.Hits, "an inactive mailbox is not searched")
}

func TestSearchMailWithoutMailboxesIsEmpty(t *testing.T) {
	t.Parallel()
	fixture := newFixture(t)
	result, err := fixture.svc.SearchMail(t.Context(), fixture.adminA, inbox.MailSearchInput{Query: "anything"})
	require.NoError(t, err)
	assert.Empty(t, result.Hits)
	assert.Empty(t, result.NextCursor)
}

// failingSearcher fails every search with err.
type failingSearcher struct{ err error }

func (s failingSearcher) Search(context.Context, search.Request) (search.Result, error) {
	return search.Result{}, s.err
}

func TestSearchMailMapsBackendFailures(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		backendErr error
		want       error
	}{
		"unavailable": {search.ErrUnavailable, model.ErrUnavailable},
		"rejected":    {search.ErrRejected, model.ErrUnavailable},
		"invalid":     {search.ErrInvalidRequest, model.ErrInvalid},
	} {
		fixture := newSearchFixture(t)
		svc := fixture.withSearch(failingSearcher{err: tc.backendErr})
		_, err := svc.SearchMail(t.Context(), fixture.adminA, inbox.MailSearchInput{Query: "a"})
		require.ErrorIs(t, err, tc.want, name)
	}
}
