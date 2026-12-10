package hook_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	corev1 "github.com/meghrazchi/concord/gen/concord/core/v1"
	"github.com/meghrazchi/concord/internal/inbox/searchindex"
	"github.com/meghrazchi/concord/internal/search"
)

// aliasTo is the core's answer for an alias whose active target mailboxes
// are mailboxIDs.
func aliasTo(mailboxIDs ...string) *corev1.ResolveRecipientResponse {
	return &corev1.ResolveRecipientResponse{
		Kind: corev1.RecipientKind_RECIPIENT_KIND_ALIAS, OrgId: orgID, DomainId: "dom_a", AliasMailboxIds: mailboxIDs,
	}
}

func TestDataIndexesAnAliasDeliveryUnderItsTargetMailbox(t *testing.T) {
	t.Parallel()
	indexer := &recordingIndexer{}
	testEnv := newEnv(t, withIndexer(indexer))
	testEnv.res.kinds["info@a.test"] = aliasTo("mbx_ana")
	assert.Equal(t, "accept", testEnv.call(t, dataReq(mime, "info@a.test")).Action)

	documents := indexer.queued()
	require.Len(t, documents, 1)
	assert.Equal(t, search.Ref{OrgID: orgID, MailboxID: "mbx_ana", MessageID: searchindex.MessageID([]byte(mime))}, documents[0].Ref)
}

func TestDataIndexesAnAliasDeliveryOncePerTargetMailbox(t *testing.T) {
	t.Parallel()
	indexer := &recordingIndexer{}
	testEnv := newEnv(t, withIndexer(indexer))
	testEnv.res.kinds["team@a.test"] = aliasTo("mbx_ana", "mbx_bo")
	testEnv.res.kinds["all@a.test"] = aliasTo("mbx_bo", "mbx_cy")
	testEnv.call(t, dataReq(mime, "team@a.test", "all@a.test", "ana@a.test"))

	documents := indexer.queued()
	require.Len(t, documents, 3, "a mailbox reached directly and through aliases holds the message once")
	ids := map[string]bool{}
	mailboxes := make([]string, 0, len(documents))
	for _, document := range documents {
		ids[document.ID()] = true
		mailboxes = append(mailboxes, document.MailboxID)
		assert.Equal(t, orgID, document.OrgID)
	}
	assert.Len(t, ids, 3, "the document of each target mailbox has its own ID")
	assert.ElementsMatch(t, []string{"mbx_ana", "mbx_bo", "mbx_cy"}, mailboxes)
}

func TestDataDoesNotIndexAliasDeliveriesToNowhere(t *testing.T) {
	t.Parallel()
	indexer := &recordingIndexer{}
	testEnv := newEnv(t, withIndexer(indexer))
	testEnv.res.kinds["wild@a.test"] = aliasTo() // a catch-all none of whose targets is an active mailbox
	testEnv.call(t, dataReq(mime, "wild@a.test", "nobody@a.test"))
	assert.Empty(t, indexer.queued())
}
