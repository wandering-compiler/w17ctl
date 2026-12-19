// Package update implements `w17ctl update`.
package update

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/wandering-compiler/w17ctl/internal/core"
)

// InstallerURL is the canonical installer of a first install (the auth
// diagnostics name it). This command does not run it — see [Cmd].
const InstallerURL = core.InstallerURL

// The auth diagnostics ask the installer which release is newest, on the
// track this command installs from, when a refusal may be an outdated client.
func init() { core.ClientLatestFn = clientLatest }

// RunInstallerFn resolves and installs a release (release.go), taking the
// installer's arguments. Indirected so tests can drive the command without a
// network or a write to a real bin directory.
var RunInstallerFn = runInstaller

// Cmd upgrades this binary in place.
//
// It resolves the release (the newest stable one, the newest of any kind on
// the prerelease track, or --version), downloads its archive and the
// release's SHA256SUMS, refuses an archive that does not match — no flag
// skips the check — and replaces the binary atomically (release.go). It
// never runs a downloaded script: install.sh is for a first install only.
//
// The newest release is chosen by semver, never by the API's order: on
// 2026-09-08 the API's first row was v0.1.0-rc.9 while rc.10 existed, and
// taking it installed the older build, which carried a defect the newer one
// fixed. install.sh's awk key orders the same way; the update tests hold the
// two to the same answer. And without --version it never installs an older
// release than the one running.
type Cmd struct {
	Version string `help:"Install this exact release instead of the newest (e.g. v0.1.0-rc.46)." placeholder:"TAG"`
	Dir     string `help:"Install into this directory instead of the one this binary is running from." placeholder:"PATH"`
	Stable  bool   `help:"Refuse prereleases. Off by default while this binary is itself a prerelease — see the note in --help."`
	DryRun  bool   `name:"dry-run" help:"Resolve the release that WOULD be installed and print it, changing nothing."`

	Check   bool   `name:"check" help:"Report what is behind — this binary, the project's sdk/go, every installed plugin — and change nothing. Run from a project; outside one only the binary is checked."`
	All     bool   `name:"all" help:"Bring everything up: the project's sdk/go (update + pin), every installed plugin, then this binary. Run from a project."`
	Console string `name:"console" placeholder:"grpcs://HOST:PORT" env:"W17_CONSOLE_ADDR" help:"gRPC endpoint of the console (for --check / --all: the SDK floor it generates against, and the lock it re-signs)."`
}

func (c *Cmd) Run() error {
	if c.Check && c.All {
		return fmt.Errorf("update: --check reports and --all applies; pass one")
	}
	if c.Check {
		return c.runCheck()
	}
	if c.All {
		return c.runAll()
	}
	return c.runSelf()
}

// runSelf is the original `w17ctl update`: this binary.
func (c *Cmd) runSelf() error {
	dir := c.Dir
	if dir == "" {
		exe, err := os.Executable()
		if err != nil {
			return fmt.Errorf("update: cannot find this binary's own path (%w) — pass --dir to say where to install", err)
		}
		// EvalSymlinks: a binary reached through a symlink (a version manager,
		// a ~/bin shim) would otherwise install beside the LINK and leave the
		// real file untouched, so `version` would keep reporting the old build
		// and the update would look like it silently did nothing.
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		dir = filepath.Dir(exe)
	}

	args := []string{"--dir", dir}
	if c.Version != "" {
		args = append(args, "--version", c.Version)
	} else if c.allowPrerelease() {
		args = append(args, "--pre")
	}
	if c.DryRun {
		args = append(args, "--print-version")
	}

	out, err := RunInstallerFn(args)
	if err != nil {
		return fmt.Errorf("update: %w", err)
	}
	if c.DryRun {
		tag := strings.TrimSpace(out)
		fmt.Printf("update: would install %s into %s\n", tag, dir)
		if tag == core.Version {
			fmt.Printf("update: that is what is already running\n")
		}
		return nil
	}
	// The one project file an upgrade leaves behind.
	//
	// A project has three guide artefacts. `w17/specs/*` (the platform
	// reference) and `w17/AGENTS.md` (the project map) are server-generated and
	// the next `codegen` refreshes both. `AGENTS.md` at the project root is
	// COMPILED INTO w17ctl — it describes the client's own command surface — so
	// it follows the BINARY, and this command is the moment the binary changed.
	//
	// A flat line rather than a check, because this process CANNOT do the
	// check: it is the OLD binary. The guide that was just installed is in the
	// new one, and nothing here can read it. `codegen` compares the stamp and
	// says so with versions attached; this only has to make sure the adopter
	// knows there is a step.
	//
	// Printed unconditionally on a real install, and not on --dry-run: nothing
	// was replaced there, so nothing went stale.
	fmt.Printf("update: your project's AGENTS.md was written by the PREVIOUS client and is " +
		"now out of date —\n" +
		"        run `w17ctl guide --force` in the project to refresh it. It ships inside\n" +
		"        w17ctl, so it is the one guide a `codegen` cannot bring up to date.\n")
	return nil
}

// OnPrereleaseTrack reports whether this binary should be offered
// prereleases — i.e. whether the installer gets `--pre`.
//
// TRUE while this binary is itself a prerelease, which is the state every
// consumer is in today: `latest` means the newest STABLE release, so a client
// that only ever offered stable upgrades would tell every current user there
// is nothing to install. It flips off by itself the moment a stable release
// is what is running — no flag day, no second thing to remember.
//
// An unset Version is a local build (`core.VersionString` reports "dev") and
// counts as a prerelease: a developer running a self-built binary who asks
// what is newest wants the newest thing that exists, and the stable track
// would resolve to nothing at all during rc.
//
// Exported because `version --check` asks the same question, and it has to
// get the SAME answer. Two copies of this rule would mean `--check` could
// report a release `update` would not install — a disagreement nobody would
// notice until it mattered.
func OnPrereleaseTrack() bool {
	return core.Version == "" || strings.Contains(core.Version, "-")
}

// allowPrerelease is OnPrereleaseTrack with this command's opt-out applied.
// `--stable` is for someone leaving the rc track deliberately.
func (c *Cmd) allowPrerelease() bool {
	return !c.Stable && OnPrereleaseTrack()
}
