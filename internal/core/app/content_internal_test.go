package app

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	contentmemory "github.com/meghrazchi/concord/internal/core/contentscore/memory"
	"github.com/meghrazchi/concord/internal/core/contentscore/rspamd"
	"github.com/meghrazchi/concord/internal/core/policy"
)

func TestBuildContentScorer(t *testing.T) {
	t.Parallel()
	scorer, err := buildContentScorer(Config{})
	require.NoError(t, err)
	assert.Nil(t, scorer, "no scorer by default: the lint runs alone")

	scorer, err = buildContentScorer(Config{ContentEnv: ContentEnv{ContentScorerDriver: contentmemory.Name}})
	require.NoError(t, err)
	assert.IsType(t, &contentmemory.Scorer{}, scorer)

	scorer, err = buildContentScorer(Config{MaxMessageBytes: 1 << 20, ContentEnv: ContentEnv{
		ContentScorerDriver: rspamd.Name, RspamdURL: "http://rspamd:11333", RspamdTimeout: time.Second,
	}})
	require.NoError(t, err)
	assert.IsType(t, &rspamd.Scorer{}, scorer)

	_, err = buildContentScorer(Config{ContentEnv: ContentEnv{ContentScorerDriver: rspamd.Name, RspamdURL: "rspamd"}})
	require.ErrorContains(t, err, "CONCORD_RSPAMD_URL")
	_, err = buildContentScorer(Config{ContentEnv: ContentEnv{ContentScorerDriver: "nope"}})
	require.ErrorContains(t, err, "unknown driver")
}

func TestContentConfig(t *testing.T) {
	t.Parallel()
	c := Config{ContentEnv: ContentEnv{
		ContentWarnScore: 2, ContentRejectScore: 4, ContentRejectScoreEstablished: 8,
		SpamWarnScore: 4, SpamRejectScore: 6, SpamScoreAllTiers: true,
	}}
	assert.Equal(t, policy.ContentConfig{
		WarnScore: 2, RejectScore: 4, EstablishedRejectScore: 8, SpamWarnScore: 4, SpamRejectScore: 6, SpamScoreAllTiers: true,
	}, c.contentConfig())
	assert.Empty(t, c.validateContent())
}
