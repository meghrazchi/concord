// Package version exposes the build version of every Concord binary.
//
// Version and Commit are set at link time by ko (.ko.yaml) and GoReleaser
// (.goreleaser.yaml):
//
//	-X github.com/meghrazchi/concord/internal/platform/version.Version=v1.2.3
//	-X github.com/meghrazchi/concord/internal/platform/version.Commit=<sha>
//
// When they are not set (go run, go test) the values fall back to "dev" and the
// VCS revision recorded by the Go toolchain, if any.
package version

import (
	"runtime"
	"runtime/debug"
)

// Version is the release version (for example "v0.1.0"). Set by -ldflags.
var Version = ""

// Commit is the full git commit SHA the binary was built from. Set by -ldflags.
var Commit = ""

const (
	devVersion    = "dev"
	unknownCommit = "unknown"
)

// Info is the resolved build information of the running binary.
type Info struct {
	// Version is the release version, "dev" when not set at link time.
	Version string `json:"version"`
	// Commit is the git commit SHA, "unknown" when it cannot be determined.
	Commit string `json:"commit"`
	// GoVersion is the Go toolchain that built the binary.
	GoVersion string `json:"go_version"`
}

// Get resolves the build information, applying the documented fallbacks.
func Get() Info { return resolve(Version, Commit, debug.ReadBuildInfo) }

func resolve(ver, commit string, readBuildInfo func() (*debug.BuildInfo, bool)) Info {
	info := Info{Version: ver, Commit: commit, GoVersion: runtime.Version()}
	if info.Version == "" {
		info.Version = devVersion
	}
	if info.Commit == "" {
		info.Commit = vcsRevision(readBuildInfo)
	}
	return info
}

// String returns a one-line human-readable description, for example
// "v0.1.0 (commit 0123abc, go1.26.0)".
func String() string { return Get().String() }

// String formats i as "<version> (commit <sha>, <go version>)".
func (i Info) String() string {
	return i.Version + " (commit " + i.Commit + ", " + i.GoVersion + ")"
}

func vcsRevision(readBuildInfo func() (*debug.BuildInfo, bool)) string {
	bi, ok := readBuildInfo()
	if !ok || bi == nil {
		return unknownCommit
	}
	for _, s := range bi.Settings {
		if s.Key == "vcs.revision" && s.Value != "" {
			return s.Value
		}
	}
	return unknownCommit
}
