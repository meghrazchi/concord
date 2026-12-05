package version

import (
	"runtime"
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestResolve(t *testing.T) {
	t.Parallel()
	none := func() (*debug.BuildInfo, bool) { return nil, false }
	cases := []struct {
		name       string
		version    string
		commit     string
		bi         func() (*debug.BuildInfo, bool)
		wantVer    string
		wantCommit string
	}{
		{name: "ldflags set", version: "v1.2.3", commit: "abc123", bi: none, wantVer: "v1.2.3", wantCommit: "abc123"},
		{
			name: "fallback to vcs revision",
			bi: func() (*debug.BuildInfo, bool) {
				return &debug.BuildInfo{Settings: []debug.BuildSetting{
					{Key: "vcs.time", Value: "x"}, {Key: "vcs.revision", Value: "def456"},
				}}, true
			},
			wantVer: "dev", wantCommit: "def456",
		},
		{
			name: "build info without revision",
			bi: func() (*debug.BuildInfo, bool) {
				return &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision"}}}, true
			},
			wantVer: "dev", wantCommit: "unknown",
		},
		{name: "no build info", bi: none, wantVer: "dev", wantCommit: "unknown"},
		{name: "nil build info", bi: func() (*debug.BuildInfo, bool) { return nil, true }, wantVer: "dev", wantCommit: "unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := resolve(tc.version, tc.commit, tc.bi)
			assert.Equal(t, tc.wantVer, got.Version)
			assert.Equal(t, tc.wantCommit, got.Commit)
			assert.Equal(t, runtime.Version(), got.GoVersion)
		})
	}
}

func TestInfoString(t *testing.T) {
	t.Parallel()
	i := Info{Version: "v0.1.0", Commit: "0123abc", GoVersion: "go1.26.0"}
	assert.Equal(t, "v0.1.0 (commit 0123abc, go1.26.0)", i.String())
}

func TestString(t *testing.T) {
	t.Parallel()
	assert.Regexp(t, `^\S+ \(commit \S+, go\S+\)$`, String())
	assert.Equal(t, String(), Get().String())
}
