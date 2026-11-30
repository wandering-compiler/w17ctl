package core

import (
	"runtime/debug"
	"strings"

	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
)

// Build-injected identity. A released binary carries all three; a locally
// built one carries none and says so.
//
// This exists because the client had NO version at all, and the cost of that
// showed up the first time a project and a console disagreed: the only way to
// say which client was running was the binary's FILE DATE. A mismatch between
// console, client and SDK is a normal condition for a hosted product — the
// three move on their own schedules — so the client has to be able to state
// which one it is before any check on that mismatch can exist.
//
//	go build -ldflags "-X .../w17ctl/internal/core.Version=v0.1.0 -X .../core.Commit=abc1234 -X .../core.BuildDate=2026-08-28T08:00:00Z"
var (
	Version   string
	Commit    string
	BuildDate string
)

// A release installed with `go install github.com/wandering-compiler/w17ctl@vX`
// carries no ldflags, but the module version it was built from is in its build
// info. Without this it called itself a local build ("dev"), and every
// refusal from a hosted console told the reader to remove the "local build"
// and install the release it already was (the plugins release workflow
// installs its pinned w17ctl this way).
func init() {
	if Version == "" {
		bi, _ := debug.ReadBuildInfo()
		Version = releaseFromBuildInfo(bi)
	}
}

// releaseFromBuildInfo is the release a binary was installed as, or "" when it
// was not installed as one: a build in a checkout says (devel), or a
// pseudo-version the toolchain derives from the checkout's commit (with
// +dirty for uncommitted changes) — the commit, not a release.
func releaseFromBuildInfo(bi *debug.BuildInfo) string {
	if bi == nil {
		return ""
	}
	v := bi.Main.Version
	if !semver.IsValid(v) || strings.Contains(v, "+") || module.IsPseudoVersion(v) {
		return ""
	}
	return v
}

// VersionString renders the build identity for `w17ctl version` and for any
// diagnostic that needs to name this binary.
//
// An unset Version means a local build rather than a release, and it says
// "dev" rather than inventing a number — a made-up version in a bug report is
// worse than an honest absence, because it reads as a release nobody can find.
func VersionString() string {
	bi, _ := debug.ReadBuildInfo()
	return versionFromBuildInfo(bi)
}

func versionFromBuildInfo(bi *debug.BuildInfo) string {
	v := Version
	if v == "" {
		v = "dev"
	}
	c := Commit
	if c == "" && bi != nil {
		// A `go install`ed binary has VCS stamps even with no ldflags.
		modified := false
		for _, s := range bi.Settings {
			switch {
			case s.Key == "vcs.revision" && len(s.Value) >= 7:
				c = s.Value[:7]
			case s.Key == "vcs.modified" && s.Value == "true":
				modified = true
			}
		}
		// Built from a tree with uncommitted changes: the revision alone
		// would name a commit this binary's code is not.
		if c != "" && modified {
			c += "+dirty"
		}
	}
	if c != "" {
		v += " (" + c + ")"
	}
	return v
}
