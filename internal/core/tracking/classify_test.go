package tracking_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/meghrazchi/concord/internal/core/tracking"
)

func TestClassify(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		agent    string
		prefetch bool
		want     tracking.Class
	}{
		"chrome":             {"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Safari/537.36", false, tracking.ClassHuman},
		"safari ios":         {"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1", false, tracking.ClassHuman},
		"chrome ios":         {"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/120.0 Mobile/15E148", false, tracking.ClassHuman},
		"apple mpp":          {"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko)", false, tracking.ClassPrefetch},
		"apple mail iphone":  {"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko)", false, tracking.ClassPrefetch},
		"gmail proxy":        {"Mozilla/5.0 (Windows NT 5.1; rv:11.0) Gecko Firefox/11.0 (via ggpht.com GoogleImageProxy)", false, tracking.ClassPrefetch},
		"yahoo proxy":        {"YahooMailProxy; https://help.yahoo.com/kb/yahoo-mail-proxy-SLN28749.html", false, tracking.ClassPrefetch},
		"declared prefetch":  {"Mozilla/5.0 Chrome/120 Safari/537", true, tracking.ClassPrefetch},
		"declared no agent":  {"", true, tracking.ClassPrefetch},
		"empty agent":        {"", false, tracking.ClassLikelyBot},
		"blank agent":        {"   ", false, tracking.ClassLikelyBot},
		"curl":               {"curl/8.4.0", false, tracking.ClassLikelyBot},
		"python":             {"python-requests/2.31", false, tracking.ClassLikelyBot},
		"go client":          {"Go-http-client/2.0", false, tracking.ClassLikelyBot},
		"googlebot":          {"Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)", false, tracking.ClassLikelyBot},
		"proofpoint":         {"Mozilla/5.0 Proofpoint URL Defense", false, tracking.ClassLikelyBot},
		"safelinks":          {"Mozilla/5.0 Microsoft Office SafeLinks", false, tracking.ClassLikelyBot},
		"headless chrome":    {"Mozilla/5.0 HeadlessChrome/120.0 Safari/537.36", false, tracking.ClassLikelyBot},
		"slack preview":      {"Slackbot-LinkExpanding 1.0", false, tracking.ClassLikelyBot},
		"unknown but normal": {"SomeMailClient/1.0", false, tracking.ClassHuman},
		"uppercase bot":      {"MYBOT/1.0", false, tracking.ClassLikelyBot},
	} {
		assert.Equal(t, tc.want, tracking.Classify(tc.agent, tc.prefetch), name)
	}
}

func TestClassifyOnlyLooksAtTheStartOfALongAgent(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", tracking.MaxUserAgentBytes) + " curl/8"
	assert.Equal(t, tracking.ClassHuman, tracking.Classify(long, false))
}

func TestMachine(t *testing.T) {
	t.Parallel()
	assert.False(t, tracking.ClassHuman.Machine())
	assert.True(t, tracking.ClassLikelyBot.Machine())
	assert.True(t, tracking.ClassPrefetch.Machine())
}
