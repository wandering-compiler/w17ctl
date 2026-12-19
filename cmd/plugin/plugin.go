package plugin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wandering-compiler/w17ctl/internal/core"
	"github.com/wandering-compiler/w17ctl/internal/lockfile"
	"github.com/wandering-compiler/w17ctl/internal/pluginfetch"
	"github.com/wandering-compiler/w17ctl/internal/sdkupdate"
	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
)

// inspectManifest ships a plugin's raw plugin.yaml + the fetched tree's digest
// and signature to the console, which parses + validates the manifest, runs the
// requirement check and returns the identity (name/version), any requirement
// warnings, and a verdict on the signature.
//
// ONE DOOR ON PURPOSE. This used to be two functions — a plain one and a signed
// one — and `plugin update` reached for the plain one, so the tree that replaces
// a plugin already running on a project was the one nobody checked. A single
// entry point that both inspects AND acts on the verdict means the check is not
// something a call site can decline to make.
//
// The client is the courier and nothing more: it computed the digest (hashing
// is not trust cryptography, and plugindigest lives in the public SDK so both
// ends get the same answer) and it carries the signature across without reading
// it. Verifying an artefact is a console job — the same rule that put
// VerifyLock there.
//
// installed may be nil for a pure parse (e.g. `plugin list`, which only needs
// the version), and fetched may be its zero value where no tree was fetched
// from a third party — the console reports that as unsigned, which is what it
// is.
func inspectManifest(cl core.CodegenConsole, manifestYAML []byte, source string,
	installed map[string]lockfile.Plugin, fetched pluginfetch.Fetched) (*codegenpb.InspectPluginManifestResponse, error) {
	var inst []*codegenpb.InstalledPlugin
	for _, p := range installed {
		inst = append(inst, &codegenpb.InstalledPlugin{Name: p.Name, Version: p.Version})
	}
	sort.Slice(inst, func(i, j int) bool { return inst[i].GetName() < inst[j].GetName() })

	resp, err := cl.InspectPluginManifest(context.Background(), &codegenpb.InspectPluginManifestRequest{
		ManifestYaml: manifestYAML,
		Source:       source,
		Installed:    inst,
		// The PUBLISHED digest, not the landed one. The signature is about the
		// bytes the registry serves; `fetched.Digest` describes the tree after
		// the client stripped it, which the publisher never had in hand.
		Digest:    fetched.PublishedDigest,
		Signature: fetched.Signature,
	})
	if err != nil {
		return nil, err
	}
	if serr := reportSignature(resp.GetName(), resp.GetSignature()); serr != nil {
		return nil, serr
	}
	return resp, nil
}

// reportSignature prints what the console concluded, and refuses only what is
// worth refusing.
//
// An INVALID signature stops the install: a tree that carries a signature which
// does not verify has been altered or signed by somebody else, and either way
// it is not what it says it is.
//
// UNSIGNED does not stop anything. Every plugin published before signing
// existed is unsigned, and refusing those would retire the catalogue on the day
// this shipped. It is said out loud instead, because "nobody checked this" is
// something an operator should know even when it is the normal case today.
func reportSignature(name string, v *codegenpb.SignatureVerdict) error {
	switch v.GetState() {
	case codegenpb.SignatureVerdict_VERIFIED:
		fmt.Fprintf(core.Stdout, "  signature ok (built against w17 %s)\n", v.GetPlatform())
		return nil
	case codegenpb.SignatureVerdict_INVALID:
		// The advice used to name ONE of two causes as if it were established —
		// "re-fetch it, and if it fails again the published release has been
		// altered". It was believed, about a release that was intact: the first
		// signed plugin failed because a digest was taken over the unpacked tree
		// instead of the published one, and that sentence sent the reader
		// looking for tampering and a bad certificate instead.
		//
		// The console can tell the two apart and now says which; this prints its
		// reason and gives the response for each, rather than choosing.
		return fmt.Errorf("%s carries a signature that does not verify: %s\n"+
			"  fix: if the bytes changed, re-fetching gets a clean tree. If it was signed by a "+
			"key this console does not trust, re-fetching changes nothing — that key has to be "+
			"in its trust set, or install a release this console can verify", name, v.GetDetail())
	case codegenpb.SignatureVerdict_SIGNED_FOR_ANOTHER_MAJOR:
		// Refused, and in DIFFERENT words from INVALID. The signature is sound
		// and the tree is exactly what was published; it was written against a
		// contract this w17 no longer serves. Telling somebody to re-fetch here
		// would send them hunting a tampering that never happened.
		return fmt.Errorf("%s was signed for another w17 plugin platform: %s\n"+
			"  why: the signature bakes the platform contract the plugin was published "+
			"against, and a major is where that contract changes — so this is the plugin "+
			"saying it was not written for this w17, not a tree that has been altered\n"+
			"  fix: install a %s published for this platform", name, v.GetDetail(), name)
	default:
		// Deliberately does not name a CAUSE. Nothing travelled with this tree
		// to verify — because it was published before signing existed, because
		// it came from the console's own catalogue where no signature is sent,
		// or because this console is older than the verdict field. All three
		// look identical from here, and a message that picked one would be
		// wrong two thirds of the time.
		fmt.Fprintf(core.Stdout, "  unsigned — nothing travelled with this tree to verify\n")
		return nil
	}
}

// refuseLocalUpdate is the rule that a directory install has nothing to update
// to, stated once so it can be tested.
//
// ⚠️ IT HAS TO REFUSE RATHER THAN BE HANDLED. The branch below this call treats
// `git`, `internal` and the empty string an older lock carries as updatable —
// so a `local` source fell through to the registry path, and `plugin update`
// would fetch whatever the catalogue serves under that name, silently
// REPLACING the tree the author was editing. The lock would then say it had
// been updated.
//
// Extracted into a function because the first version of this guard lived
// inline and NO TEST COVERED IT: disabling it left the build green, which is
// the failure mode a guard is written to avoid.
func refuseLocalUpdate(name, source string) error {
	if source != "local" {
		return nil
	}
	return fmt.Errorf(
		"plugin update: %s was installed from a directory, so there is no release to "+
			"update it to\n"+
			"  why: a local install records no repository and no commit — `source: local` is "+
			"the lock saying provenance was not available, not a pin to move\n"+
			"  fix: `w17ctl plugin update %s --from <dir>` takes the tree again after editing it, "+
			"or install a published version to leave the dev loop", name, name)
}

// installedFromLock reads the installed-plugin set from the lock at lockPath
// via the offline lockfile reader (no lockpb). A missing/unreadable lock yields
// an empty map (a fresh project has no installs yet).
func installedFromLock(lockPath string) map[string]lockfile.Plugin {
	out := map[string]lockfile.Plugin{}
	lk, err := lockfile.Load(lockPath)
	if err != nil {
		return out
	}
	for _, p := range lk.Plugins {
		out[p.Name] = p
	}
	return out
}

// lockProtoDir resolves the project's proto dir from the console's lock
// projection (DescribeLock) — where plugins install under
// `<proto_dir>/plugins/<name>`. Best-effort: falls back to "proto".
func lockProtoDir(console, root string) string {
	if view, err := core.DescribeLockFromRoot(console, root); err == nil && view.GetProtoDir() != "" {
		return view.GetProtoDir()
	}
	return "proto"
}

// dialCodegen resolves the console address + dials CodegenService for the
// plugin commands. The caller closes the returned conn.
func dialCodegen(console string) (core.CodegenConsole, *grpc.ClientConn, error) {
	addr, err := core.ResolveConsoleAddr(console)
	if err != nil {
		return nil, nil, err
	}
	cl, conn, err := core.DialCodegen(addr)
	if err != nil {
		return nil, nil, fmt.Errorf("connect %s: %w", addr, err)
	}
	return cl, conn, nil
}

// catalogue reports what the organisation's registry publishes, by reading its
// tags — one entry per plugin, at its highest release.
//
// It used to ask the console, which carried a catalogue compiled into it and
// answered from that. The console stopped serving plugin trees when a version
// became a git tag, so the question moved to where the answer now lives. The
// client does the listing for the same reason it does the fetching: the
// registry may be a repository only this machine's credentials can reach.
//
// Best effort by design. A registry that cannot be reached must not stop
// `plugin list` from reporting what the LOCK says is installed — that half is
// local, always available, and usually the half being asked about.
func catalogue(_ core.CodegenConsole) ([]*codegenpb.CataloguePlugin, error) {
	repo := pluginsRepo()
	names, err := pluginfetch.PublishedPlugins(context.Background(), repo)
	if err != nil {
		return nil, err
	}
	out := make([]*codegenpb.CataloguePlugin, 0, len(names))
	for _, n := range names {
		v, verr := pluginfetch.LatestVersion(context.Background(), repo, n)
		if verr != nil {
			continue
		}
		out = append(out, &codegenpb.CataloguePlugin{
			Name: n, Version: strings.TrimPrefix(v, "v"), Description: repo,
		})
	}
	return out, nil
}

// commitPin returns the plugin's git pin when it names a commit rather than a
// release, nil otherwise.
func commitPin(p lockfile.Plugin) *lockfile.GitPin {
	if p.Git == nil || !pluginfetch.PinnedToCommit(p.Git.Ref) {
		return nil
	}
	return p.Git
}

// printCommitPinned is the row of a plugin the lock pins to a commit.
//
// Its version column used to be the version the tree's plugin.yaml declares,
// and an unreleased tree declares the version it is HEADING for: a pin taken
// before `rc.25` was tagged read as `rc.25 outdated`, which says "rc.25, a bump
// away" while every commit between the pin and the tag — a breaking release
// included — was missing. A consumer planned an adoption on that line and found
// out from compile errors. So the row says what the pin is: a commit, and
// whether a release's tag points at it.
func printCommitPinned(name, declared, served, source string, pin *lockfile.GitPin) {
	repo := pin.Repo
	if repo == "" {
		repo = pluginsRepo()
	}
	release, err := pluginfetch.ReleaseAtCommit(context.Background(), repo, name, pin.Ref)
	fmt.Fprintf(core.Stdout, "%-20s %-12s %-9s (%s)\n", name, "@"+shortSHA(pin.Ref), "commit", source)
	switch {
	case err != nil:
		fmt.Fprintf(core.Stdout, "  pinned to commit %s; whether it is a release could not be checked (%v)\n",
			shortSHA(pin.Ref), firstLine(err.Error()))
	case release != "":
		fmt.Fprintf(core.Stdout, "  pinned to commit %s, the commit of release %s\n", shortSHA(pin.Ref), release)
	default:
		fmt.Fprintf(core.Stdout, "  pinned to commit %s, which is NOT a release: its plugin.yaml says %s, the version\n"+
			"  that tree was heading for — the release %s may hold changes this commit lacks\n",
			shortSHA(pin.Ref), declared, declared)
	}
	if served != "" && strings.TrimPrefix(release, "v") != served {
		fmt.Fprintf(core.Stdout, "  newest release %s — `w17ctl plugin update %s --to v%s` (it prints the CHANGELOG's \"read first\" sections on the way)\n",
			served, name, served)
	}
}

// firstLine is the first line of s.
func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// pluginVersionIsBehind reports whether `installed` is strictly older than the
// version the registry serves. Both are OUR tag format, so the ordering is
// [pluginfetch.CompareVersions] — which selects prereleases, the only kind of
// release a plugin has today.
//
// It answers false whenever there is nothing to compare — an empty served
// version (the registry does not carry this plugin), an empty installed
// version, or two equal ones. An unparseable version sorts BELOW every real
// one in that ordering, so an installed copy whose version is not a version
// reads as behind; that is the right advice and not a guess. A listing that
// cries wolf is not read, which is the failure mode this row exists to fix, so
// the only thing it must never do is call a current copy outdated.
func pluginVersionIsBehind(installed, served string) bool {
	if installed == "" || served == "" || installed == served {
		return false
	}
	return pluginfetch.CompareVersions(installed, served) < 0
}

// catalogueError turns the two refusals a catalogue RPC has that the operator
// can act on into CLI sentences.
//
// NotFound: the server's refusal already names what this console DOES serve;
// what it cannot know is which command lists it.
//
// Unimplemented: the console predates the catalogue RPCs. gRPC renders that as
// `unknown method FetchPlugin for service w17lock.console.rpc.Codegen`, which
// names a symbol and not a situation — and the situation is the whole point of
// this move, so it is the one failure that must not read as an internal error.
// The client no longer carries a catalogue, so an old console cannot serve
// `plugin install` at all; the fix is a console DEPLOY, and nothing about the
// raw status says so.
//
// Everything else passes through unchanged: a connect error, or an INTERNAL
// from a console that cannot read its own catalogue, is not "you asked for the
// wrong plugin", and dressing it as one sends the operator to the wrong place.
func catalogueError(op string, err error) error {
	st, ok := status.FromError(err)
	if !ok {
		return fmt.Errorf("%s: %w", op, err)
	}
	switch st.Code() {
	case codes.NotFound:
		return fmt.Errorf("%s: %s\n  fix: `w17ctl plugin list` names what this console serves", op, st.Message())
	case codes.Unimplemented:
		return fmt.Errorf(
			"%s: this console is older than this client.\n"+
				"  why: the client fetches a plugin from its registry and asks the console to\n"+
				"       validate the manifest before anything is written. That method is missing\n"+
				"       here, so the console cannot vouch for what was fetched — and installing\n"+
				"       without it would put an unchecked tree in the project.\n"+
				"  fix: deploy a console built from this version (or pin an older w17ctl).\n"+
				"  raw: %s", op, st.Message(),
		)
	}
	return fmt.Errorf("%s: %w", op, err)
}

// ListCmd implements `w17ctl plugin list`. Asks the console for its plugin
// catalogue and cross-references the lock's `plugins[]` to surface install
// state. One line per plugin; reports "no plugins available" when the console
// serves none and the lock records none.
type ListCmd struct {
	LockPath string `name:"lock" placeholder:"PATH" default:"w17/lock.yaml" help:"Path to the lock file."`
	Console  string `name:"console" placeholder:"grpcs://HOST:PORT" env:"W17_CONSOLE_ADDR" help:"gRPC endpoint of the console. Optional — falls back to the console you are logged in to, then the binary's compile-time default. Serves the plugin catalogue."`
}

func (c *ListCmd) Run() error {
	installed := installedFromLock(c.LockPath)

	cl, conn, err := dialCodegen(c.Console)
	if err != nil {
		return fmt.Errorf("plugin list: %w", err)
	}
	defer func() { _ = conn.Close() }()

	served, err := catalogue(cl)
	if err != nil {
		return fmt.Errorf("plugin list: %w", err)
	}
	if len(served) == 0 && len(installed) == 0 {
		fmt.Fprintln(core.Stdout, "no plugins available (console catalogue empty; no installs in lock)")
		return nil
	}

	// Everything the registry serves — always listed, so the version install
	// would record is visible next to what is installed.
	//
	// Both versions are kept, because an installed plugin's own version is not
	// the answer to "am I current". This listing used to OVERWRITE the served
	// version with the installed one, so the only row that could ever reveal a
	// newer release was a row for a plugin nobody had installed yet — and the
	// comment above it claimed the opposite: a fix released six weeks
	// earlier could be reported as live by a consumer whose tooling had no way
	// to say their copy was behind.
	type row struct {
		name      string
		version   string // what is installed, or what the registry serves when nothing is
		served    string // what the registry serves; "" when it does not carry this plugin
		source    string
		desc      string
		installed bool
		pin       *lockfile.GitPin // set when the lock pins a commit, not a release
	}
	rows := []row{}
	seen := map[string]bool{}
	for _, p := range served {
		r := row{name: p.GetName(), version: p.GetVersion(), served: p.GetVersion(), source: "console", desc: p.GetDescription()}
		if inst, ok := installed[p.GetName()]; ok {
			r.installed = true
			r.version = inst.Version
			r.source = inst.Source
			r.pin = commitPin(inst)
		}
		rows = append(rows, r)
		seen[p.GetName()] = true
	}
	// Lock-only entries (e.g. installed from a URL, or from a console whose
	// catalogue no longer carries the plugin) get a separate "external" row.
	// v1 has no URL plugins, but the listing has to surface them when they
	// appear.
	for name, inst := range installed {
		if seen[name] {
			continue
		}
		rows = append(rows, row{
			name:      name,
			version:   inst.Version,
			source:    inst.Source,
			installed: true,
			pin:       commitPin(inst),
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].name < rows[j].name })

	for _, r := range rows {
		if r.pin != nil {
			printCommitPinned(r.name, r.version, r.served, r.source, r.pin)
			if d := firstSentence(r.desc); d != "" {
				fmt.Fprintf(core.Stdout, "  %s\n", d)
			}
			continue
		}
		state := "available"
		if r.installed {
			state = "installed"
			if pluginVersionIsBehind(r.version, r.served) {
				state = "outdated"
			}
		}
		fmt.Fprintf(core.Stdout, "%-20s %-12s %-9s (%s)\n", r.name, r.version, state, r.source)
		// Name the release `plugin update` would bring, and only when it is
		// genuinely ahead. A registry BEHIND the installed copy is a local or
		// vendored tree, not a problem, and calling that "outdated" would send
		// someone to downgrade.
		if state == "outdated" {
			fmt.Fprintf(core.Stdout, "  registry serves %s — `w17ctl plugin update %s`\n", r.served, r.name)
		}
		// The description answers "what is this for", which is otherwise only
		// discoverable by installing the plugin and reading its manifest.
		if d := firstSentence(r.desc); d != "" {
			fmt.Fprintf(core.Stdout, "  %s\n", d)
		}
	}
	return nil
}

// InstallCmd implements `w17ctl plugin install <name|url>`.
//
// v1 supports name-only — the named plugin must exist in the console's
// catalogue. URLs are accepted at the argument layer to reserve the surface
// for v2 but rejected at the handler with a steering message.
//
// Install:
//
//  1. Resolve the project root + lock.
//  2. Refuse if `<name>` is already in lock.plugins[], or if
//     `<root>/<proto_dir>/plugins/<name>/` already exists — v1 has no
//     `remove`, so the operator cleans up first. Both are local checks and
//     run BEFORE the console is dialled: a repeat install should not stream a
//     plugin tree only to refuse it.
//  3. Stream the plugin from the console into a sibling STAGING dir.
//  4. Validate the staged plugin.yaml server-side (InspectPluginManifest):
//     manifest errors, name/dir disagreement, requirement warnings.
//  5. Append `PluginInstall{name, version, source: "internal"}` to the lock
//     via EditLock (the server appends + re-signs).
//  6. Only then rename the staged tree into place.
type InstallCmd struct {
	Source  string `arg:"" name:"name|repo#tag" help:"Plugin name (the console's catalogue), or a release in a repository: <repo>#<plugin>/<version>."`
	Console string `name:"console" placeholder:"grpcs://HOST:PORT" env:"W17_CONSOLE_ADDR" help:"gRPC endpoint of the console. Optional — falls back to the console you are logged in to, then the binary's compile-time default. Serves the plugin catalogue + validates the manifest."`
}

// looksLikeLocalDir reports whether a source names a directory on disk rather
// than a plugin in a registry.
//
// A PATH SEPARATOR is the whole test, and it is deliberately not "does this
// directory exist". A plugin name is a bare identifier (`auth`), so `auth` is
// always the registry and `./auth` is always the tree in front of you — and
// nobody has to know which files happen to sit in their working directory for
// the command to mean one thing. A rule that depended on that would install
// from the registry or from disk depending on where it was run.
func looksLikeLocalDir(s string) bool {
	s = strings.TrimSpace(s)
	return s != "" && (strings.ContainsRune(s, '/') || strings.ContainsRune(s, os.PathSeparator)) &&
		!isPluginURL(s) && !looksLikeGitSpec(s)
}

func (c *InstallCmd) Run() error {
	var git *gitSpec
	local := looksLikeLocalDir(c.Source)
	if local {
		// Nothing to resolve: the tree is right there. The rendering and the
		// unpacking happen in pluginfetch.FromDir, so what lands is what a
		// consumer receives and not what the author has on disk.
	} else if looksLikeGitSpec(c.Source) {
		spec, err := parseGitSpec(c.Source)
		if err != nil {
			return fmt.Errorf("plugin install: %w", err)
		}
		git = &spec
	} else if name := strings.TrimSpace(c.Source); name != "" && !isPluginURL(name) {
		// A bare name is the organisation's own registry with the URL filled
		// in, resolved to its highest published release. Same mechanism, same
		// pin recorded — the only difference is who typed the repository.
		repo := pluginsRepo()
		version, verr := pluginfetch.LatestVersion(context.Background(), repo, name)
		if verr != nil {
			// The hint belongs ONLY to a registry that answered. Telling
			// someone whose remote is unreachable to go and read a list they
			// also cannot fetch sends them at the wrong problem.
			if errors.Is(verr, pluginfetch.ErrNoReleases) {
				return fmt.Errorf("plugin install: %w\n  fix: `w17ctl plugin list` names what this registry publishes", verr)
			}
			return fmt.Errorf("plugin install: %w", verr)
		}
		git = &gitSpec{Repo: repo, Plugin: name, Version: version}
	} else if isPluginURL(c.Source) {
		return fmt.Errorf(
			"plugin install: a repository install names the RELEASE too — `<repo>#<plugin>/<version>`.\n"+
				"  got:  %s\n"+
				"  want: %s#auth/v0.1.0-rc.1\n"+
				"  why:  a plugin version is a git tag, so the thing to install is a tag and not a repository",
			c.Source, strings.TrimSuffix(strings.TrimSpace(c.Source), "/"),
		)
	}

	name := strings.TrimSpace(c.Source)
	if git != nil {
		name = git.Plugin
	}
	if local {
		// The MANIFEST names it, not the path. A directory can be called
		// anything — `./plugins/payment`, `./p`, `.` — and the plugin's
		// identity is the one thing a tree is required to declare. Taking the
		// basename would let a rename on disk change what gets installed.
		n, nerr := pluginfetch.NameInDir(c.Source)
		if nerr != nil {
			return fmt.Errorf("plugin install: %w", nerr)
		}
		name = n
	}
	if name == "" {
		return fmt.Errorf("plugin install: name argument is required")
	}

	root, err := core.FindProjectRoot()
	if err != nil {
		return fmt.Errorf("plugin install: %w", err)
	}
	lockPath := filepath.Join(root, "w17", "lock.yaml")
	protoDir := lockProtoDir(c.Console, root)

	installed := installedFromLock(lockPath)
	if _, dup := installed[name]; dup {
		return fmt.Errorf(
			"plugin install: %q already recorded in lock.plugins[]. v1 has no `plugin remove`;\n"+
				"  fix: manually `rm -rf %s` AND delete the lock entry (re-sign via `w17ctl <op>`) before reinstalling",
			name, filepath.Join(root, protoDir, "plugins", name),
		)
	}
	targetDir := filepath.Join(root, protoDir, "plugins", name)
	if _, statErr := os.Stat(targetDir); statErr == nil {
		return fmt.Errorf(
			"plugin install: %s already exists. v1 has no `plugin remove`;\n"+
				"  fix: manually `rm -rf %s` before reinstalling",
			targetDir, targetDir,
		)
	}

	cl, conn, err := dialCodegen(c.Console)
	if err != nil {
		return fmt.Errorf("plugin install: %w", err)
	}
	defer func() { _ = conn.Close() }()

	// Staged into a sibling temp dir rather than written straight to
	// targetDir: a failure anywhere below — stream, manifest refusal, or
	// EditLock — must leave the project exactly as it was, and a half-written
	// plugin tree that the "already exists" guard then blocks is the worst of
	// both outcomes.
	staging, err := newStagingDir(filepath.Join(root, protoDir, "plugins"), name)
	if err != nil {
		return err
	}
	var (
		manifestData []byte
		fetched      pluginfetch.Fetched
		manifestFrom string
	)
	if local {
		fetched, err = pluginfetch.FromDir(c.Source, staging)
		if err != nil {
			_ = os.RemoveAll(staging)
			return err
		}
		manifestData, err = os.ReadFile(filepath.Join(staging, "plugin.yaml"))
		if err != nil {
			_ = os.RemoveAll(staging)
			return fmt.Errorf("plugin install: read rendered manifest: %w", err)
		}
		manifestFrom = c.Source + "/plugin.yaml"
	} else if git != nil {
		// The client fetches; the console still decides. Cloning is transport,
		// the same class of work as dialling or writing files — what stays
		// server-side is every judgement about the tree, starting with the
		// manifest check two statements below.
		fetched, err = pluginfetch.Fetch(context.Background(),
			git.source(), staging)
		if err != nil {
			_ = os.RemoveAll(staging)
			return fmt.Errorf("plugin install: %w", err)
		}
		manifestData, err = os.ReadFile(filepath.Join(staging, "plugin.yaml"))
		if err != nil {
			_ = os.RemoveAll(staging)
			return fmt.Errorf("plugin install: read fetched manifest: %w", err)
		}
		manifestFrom = git.Repo + "#" + git.Ref() + "/plugin.yaml"
	} else {
		// Unreachable, and it says so rather than reaching for a third source.
		//
		// Every path above either sets `local` or resolves a `git` spec — a bare
		// name included, which is this organisation's registry with the URL
		// filled in — and an empty argument was refused where the name was
		// checked. What used to be here asked the CONSOLE for the bytes, and it
		// was the one install path with no digest and no signature to verify. A
		// fall-back for a case that cannot happen is a hole nobody looks at.
		_ = os.RemoveAll(staging)
		return fmt.Errorf("plugin install: %q resolved to neither a directory nor a release — "+
			"this is a bug in w17ctl, not in your project", c.Source)
	}

	// Parse + validate the manifest + run the requirement check server-side,
	// and hand over the digest and signature for the console to verify.
	manifest, err := inspectManifest(cl, manifestData, manifestFrom, installed, fetched)
	if err != nil {
		_ = os.RemoveAll(staging)
		return catalogueError("plugin install", err)
	}
	if manifest.GetName() != name {
		_ = os.RemoveAll(staging)
		return fmt.Errorf(
			"plugin install: manifest name %q does not match catalog dir %q\n"+
				"  why: install path basename + manifest name must agree so `w17ctl plugin <op> %s` is unambiguous",
			manifest.GetName(), name, name,
		)
	}
	printManifestWarnings("plugin install", manifest)

	// Record the install in the lock via the InstallPlugin EditLock intent
	// (the server appends + re-signs; the client ships opaque lock bytes).
	// Read → EditLock → atomic write under the update lock (a concurrent
	// `push` cannot interleave and drop this entry; a crash leaves the old
	// lock, never a truncated one). A missing lock is still bootstrapped.
	if err := func() error {
		release, err := lockfile.ForUpdate(lockPath)
		if err != nil {
			return fmt.Errorf("plugin install: lock for update: %w", err)
		}
		defer release()
		lockBytes, readErr := os.ReadFile(lockPath)
		if readErr != nil && !os.IsNotExist(readErr) {
			return fmt.Errorf("plugin install: read lock: %w", readErr)
		}
		newBytes, err := core.EditLock(c.Console, lockBytes, &codegenpb.LockEditIntent{
			Intent: &codegenpb.LockEditIntent_InstallPlugin{
				InstallPlugin: installIntent(manifest.GetName(), manifest.GetVersion(), git, local, fetched),
			},
		})
		if err != nil {
			return fmt.Errorf("plugin install: record in lock: %w", err)
		}
		if err := lockfile.WriteAtomic(lockPath, newBytes, 0o644); err != nil {
			return fmt.Errorf("plugin install: write lock: %w", err)
		}
		return nil
	}(); err != nil {
		_ = os.RemoveAll(staging)
		return err
	}
	// Lock persisted — same-filesystem sibling rename, so the tree appears
	// whole or not at all.
	if err := os.Rename(staging, targetDir); err != nil {
		_ = os.RemoveAll(staging)
		return fmt.Errorf("plugin install: install staged tree for %s: %w", name, err)
	}
	if git != nil {
		fmt.Fprintf(core.Stdout, "plugin install: %s@%s → %s (from %s at %s, lock re-signed)\n",
			manifest.GetName(), manifest.GetVersion(), targetDir, git.Tag(), shortSHA(fetched.SHA))
	} else {
		fmt.Fprintf(core.Stdout, "plugin install: %s@%s → %s (lock re-signed)\n", manifest.GetName(), manifest.GetVersion(), targetDir)
	}
	printActivationHint(manifest.GetName())
	return nil
}

// printActivationHint tells the operator the step that installing does NOT do.
//
// Installing writes the plugin's tree and records it in the lock. It does not
// switch anything on: a plugin is activated by naming it in a domain's
// `(w17.domain).plugins`, and until that happens `codegen` emits nothing for
// it — no file, no mention, no warning, which reads as a broken plugin.
//
// Printed here rather than documented somewhere because this is the moment the
// question is asked, and everything needed to answer it is in hand.
func printActivationHint(name string) {
	fmt.Fprintf(core.Stdout, `
Installing does not enable it. Add the plugin to a domain's sentinel
(<proto-dir>/domains/<domain>/w17.proto):

    import "w17/domain.proto";

    option (w17.domain) = {
      plugins: [
        { source_name: %q }
      ]
    };

then run `+"`w17ctl codegen --force`"+`. Until a domain names it, codegen emits
nothing for this plugin.
`, name)
}

// firstSentence trims a manifest description to its first sentence, so a list
// of plugins stays a list rather than becoming a page.
func firstSentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if i := strings.Index(s, ". "); i > 0 {
		return s[:i+1]
	}
	const max = 96
	if len(s) > max {
		return strings.TrimSpace(s[:max]) + "…"
	}
	return s
}

// UpdateCmd implements `w17ctl plugin update <name>` and
// `w17ctl plugin update --all`. Both branches share the same
// per-plugin logic; --all just iterates over every installed
// plugin in the lock.
//
// Per-plugin update:
//
//  1. Lock entry must exist for `<name>` (otherwise the operator
//     wants `plugin install` instead).
//  2. The console's catalogue must carry `<name>` (URL-installed
//     plugins can't be updated through this path).
//  3. The fetched manifest is validated server-side; CheckRequires runs
//     against the running w17 version.
//  4. The refreshed tree is staged, then swapped in. The manifest's
//     `version` becomes the new `lock.plugins[].version`.
//  5. Lock is re-signed once at the end (one save per command
//     run regardless of how many plugins update).
type UpdateCmd struct {
	Name    string `arg:"" optional:"" name:"name" help:"Installed plugin to refresh. Mutually exclusive with --all."`
	All     bool   `name:"all" help:"Update every plugin recorded in lock.plugins[]."`
	To      string `name:"to" placeholder:"vX.Y.Z" help:"For a git-sourced plugin: the release to move to. Omitted, the highest published one is used (release candidates included). Refused with --all, which spans plugins whose version lines are independent."`
	From    string `name:"from" placeholder:"DIR" help:"Take the plugin again from a plugin tree on disk (the directory holding plugin.yaml) instead of a release — the loop for testing a tree before it is tagged. Records source: local. One plugin at a time; refused with --all and --to."`
	Console string `name:"console" placeholder:"grpcs://HOST:PORT" env:"W17_CONSOLE_ADDR" help:"gRPC endpoint of the console. Optional — falls back to the console you are logged in to, then the binary's compile-time default. Serves the plugin catalogue + validates the manifest."`
	NoTidy  bool   `name:"no-tidy" help:"Skip the closing go mod tidy of the project's modules that build against a plugin tree through a replace (a local go of the module's version, or docker)."`
}

func (c *UpdateCmd) Run() error {
	if c.All && c.Name != "" {
		return fmt.Errorf("plugin update: pass --all OR a name, not both")
	}
	if !c.All && c.Name == "" {
		return fmt.Errorf("plugin update: pass a plugin name or --all")
	}
	if c.From != "" && (c.All || c.To != "") {
		return fmt.Errorf("plugin update: --from takes ONE plugin from a directory; it does not combine with --all or --to")
	}
	if c.To != "" && c.All {
		return fmt.Errorf(
			"plugin update: --to names ONE release, and --all spans plugins whose version lines are independent\n"+
				"  fix: `w17ctl plugin update <name> --to %s`", c.To)
	}

	root, err := core.FindProjectRoot()
	if err != nil {
		return fmt.Errorf("plugin update: %w", err)
	}
	lockPath := filepath.Join(root, "w17", "lock.yaml")

	installed := installedFromLock(lockPath)
	var targets []string
	if c.All {
		for name := range installed {
			targets = append(targets, name)
		}
		sort.Strings(targets)
	} else {
		targets = []string{c.Name}
	}
	if len(targets) == 0 {
		fmt.Fprintln(core.Stdout, "plugin update: no installed plugins")
		return nil
	}

	cl, conn, err := dialCodegen(c.Console)
	if err != nil {
		return fmt.Errorf("plugin update: %w", err)
	}
	defer func() { _ = conn.Close() }()

	protoDir := lockProtoDir(c.Console, root)
	// Each refresh is staged into a sibling temp dir (never the live
	// tree) so a failure — fetch, EditLock, or a sibling update in an
	// --all run — leaves every live plugin dir AND the lock untouched.
	// Only after the EditLock write succeeds are the staged trees swapped in.
	type stagedSwap struct{ target, staging string }
	var swaps []stagedSwap
	removeStaging := func() {
		for _, s := range swaps {
			_ = os.RemoveAll(s.staging)
		}
	}
	// pending collects the per-plugin version bumps to apply in one batched
	// SetPluginVersions EditLock at the end (so a --all run re-signs once).
	var pending []*codegenpb.PluginVersion
	for _, name := range targets {
		existing, ok := installed[name]
		if !ok {
			removeStaging()
			return fmt.Errorf("plugin update: %q is not installed (run `w17ctl plugin install %s` first)", name, name)
		}
		// `internal` and `git` are now the same road. `internal` always meant
		// "the organisation's own catalogue", and that catalogue became the
		// organisation's own REGISTRY — so an update refreshes it by name from
		// there and records the pin it did not have before. Every plugin
		// installed before the registry existed migrates on its first update,
		// which is the only moment the information needed to pin it is in hand.
		// ⚠️ A LOCAL PLUGIN IS REFUSED HERE, and it has to be refused rather
		// than handled. `isGit` below is true for `git`, `internal` and the
		// empty string an older lock carries — so a `local` source fell into
		// the else branch and `plugin update` fetched from the REGISTRY,
		// silently replacing a dev tree with whatever the catalogue serves
		// under that name. The tree the author was working on would be gone
		// and the lock would say it had been updated.
		if c.From == "" {
			if lerr := refuseLocalUpdate(name, existing.Source); lerr != nil {
				removeStaging()
				return lerr
			}
		}
		isGit := existing.Source == "git" || existing.Source == "internal" || existing.Source == ""
		if c.From == "" && !isGit {
			// A source nothing here can refresh: a legacy `url:` entry. No
			// w17ctl or console ever wrote one, and the console now refuses
			// to decode a lock carrying one, so a project holding it cannot
			// codegen or push until the entry is removed — this branch is
			// reached only because the client reads the lock offline. Skip
			// with a warning rather than abort, so --all still updates what
			// it can and says what it left.
			// "catalogue" used to be one of the answers here, and it is not a
			// place any more — naming it sends the reader looking for a console
			// that no longer serves plugins. `internal` is this organisation's
			// own registry, which is where those entries migrate to.
			fmt.Fprintf(core.Stdout, "plugin update: skipping %s (source=%s; only git and `internal` plugins can be refreshed, `internal` being this organisation's own registry)\n", name, existing.Source)
			continue
		}

		target := filepath.Join(root, protoDir, "plugins", name)
		staging, err := newStagingDir(filepath.Join(root, protoDir, "plugins"), name)
		if err != nil {
			return err
		}
		var (
			manifestData []byte
			fetched      pluginfetch.Fetched
			manifestFrom string
		)
		// There is no branch here any more, and `isGit` is why: the gate above
		// skips every source this cannot refresh, so reaching this line means
		// `git`, `internal` or the empty string an older lock carries — all of
		// which the registry serves. The `else` that used to be here asked the
		// CONSOLE for the bytes: a retired RPC, and the one refresh path with
		// no digest and no signature to verify.
		if c.From != "" {
			// A tree on disk, rendered the way a consumer receives it — the
			// same path `plugin install <dir>` takes. Whatever the plugin was
			// installed from before, it is `local` from here on, and the lock
			// says so instead of keeping a release pin nobody fetched.
			manifestData, fetched, err = updateFromDir(c.From, name, staging)
			if err != nil {
				_ = os.RemoveAll(staging)
				removeStaging()
				return err
			}
			swaps = append(swaps, stagedSwap{target: target, staging: staging})
			manifest, merr := inspectManifest(cl, manifestData, c.From+"/plugin.yaml", installed, fetched)
			if merr != nil {
				removeStaging()
				return catalogueError("plugin update", merr)
			}
			printManifestWarnings("plugin update", manifest)
			pending = append(pending, &codegenpb.PluginVersion{Name: name, Version: manifest.GetVersion(), Source: "local"})
			fmt.Fprintf(core.Stdout, "plugin update: %s → %s (from %s)\n", name, manifest.GetVersion(), c.From)
			continue
		}
		manifestData, fetched, err = updateFromGit(c.To, name, existing, staging)
		if pinned, isPinned := asCommitPinned(err); isPinned && c.All {
			// A sweep skips what it cannot move and keeps going, exactly as
			// it does for a legacy `url:` source two branches up. Returning
			// here aborted the whole run — and since `--to` is refused WITH
			// `--all`, EVERY sweep over a project holding one commit-pinned
			// plugin updated nothing at all.
			fmt.Fprintln(core.Stdout, pinned.skipLine())
			_ = os.RemoveAll(staging)
			continue
		}
		if err != nil {
			_ = os.RemoveAll(staging)
			removeStaging()
			return err
		}
		// fetched.Repo, not existing.Git.Repo: a plugin migrating from
		// `internal` has no pin yet, so the lock's is nil and reaching
		// through it panics. What was actually fetched always knows.
		manifestFrom = fetched.Repo + "#" + fetched.Ref + "/plugin.yaml"
		// Registered for cleanup only once the fetch has produced a tree, so
		// the failure arms above don't have to distinguish "staged" from
		// "about to be staged".
		swaps = append(swaps, stagedSwap{target: target, staging: staging})

		// Signed exactly as install is. An update is how a plugin's bytes
		// actually change on a project that already runs it, so a check that
		// covered only the first install would be checking the case that
		// matters least.
		manifest, err := inspectManifest(cl, manifestData, manifestFrom, installed, fetched)
		if err != nil {
			removeStaging()
			return catalogueError("plugin update", err)
		}
		if manifest.GetName() != name {
			removeStaging()
			return fmt.Errorf("plugin update: manifest name %q does not match catalog dir %q", manifest.GetName(), name)
		}
		printManifestWarnings("plugin update", manifest)
		if isGit {
			printReadFirst(name, existing, manifest.GetVersion(), staging)
		}

		// Queue the version bump for the batched EditLock.
		pending = append(pending, updateIntent(name, manifest.GetVersion(), isGit, existing, fetched))
		if isGit {
			fmt.Fprintf(core.Stdout, "plugin update: %s → %s (%s at %s)\n",
				name, manifest.GetVersion(), fetched.Ref, shortSHA(fetched.SHA))
		} else {
			fmt.Fprintf(core.Stdout, "plugin update: %s → %s\n", name, manifest.GetVersion())
		}
	}

	if len(pending) == 0 {
		removeStaging()
		return nil
	}
	// Persist all version bumps via one SetPluginVersions EditLock (server
	// mutates + re-signs; client ships opaque lock bytes).
	// Read → EditLock → atomic write under the update lock.
	if err := core.EditLockOnDisk("plugin update", c.Console, lockPath, &codegenpb.LockEditIntent{
		Intent: &codegenpb.LockEditIntent_SetPluginVersions{
			SetPluginVersions: &codegenpb.SetPluginVersionsIntent{Plugins: pending},
		},
	}); err != nil {
		// Lock not updated → leave every live dir untouched; drop the
		// staged trees so a retry starts clean.
		removeStaging()
		return err
	}
	// Lock persisted. Swap each staged tree into place — same-filesystem
	// sibling rename, so the replace is atomic per plugin.
	for _, s := range swaps {
		if err := os.RemoveAll(s.target); err != nil {
			return fmt.Errorf("plugin update: replace %s: %w", s.target, err)
		}
		if err := os.Rename(s.staging, s.target); err != nil {
			return fmt.Errorf("plugin update: install staged tree for %s: %w", s.target, err)
		}
	}
	fmt.Fprintln(core.Stdout, "plugin update: lock re-signed")
	// A module of the project that builds against a plugin's library through
	// a `replace` into the tree (a worker using the cluster plugin) has not
	// seen the new tree's imports yet: tidy it, or its standalone build fails
	// on a go.sum entry the new tree needs.
	if !c.NoTidy {
		sdkupdate.TidyPluginDependents(core.Stdout, root)
	}
	return nil
}

// updateFromDir renders the plugin tree at dir into staging and checks it is
// the plugin being updated: the manifest names a plugin, not the directory.
// printManifestWarnings shows what the console said about a manifest it
// accepted. Every path that takes a plugin in says it, because a warning shown
// on one of them only is a warning the other paths' callers never read — CI
// renders every example through `update --from`.
func printManifestWarnings(verb string, manifest interface{ GetWarnings() []string }) {
	for _, w := range manifest.GetWarnings() {
		fmt.Fprintf(core.Stdout, "%s: warning: %s\n", verb, w)
	}
}

func updateFromDir(dir, name, staging string) ([]byte, pluginfetch.Fetched, error) {
	got, err := pluginfetch.NameInDir(dir)
	if err != nil {
		return nil, pluginfetch.Fetched{}, fmt.Errorf("plugin update: --from %s: %w", dir, err)
	}
	if got != name {
		return nil, pluginfetch.Fetched{}, fmt.Errorf("plugin update: --from %s holds plugin %q, not %q", dir, got, name)
	}
	fetched, err := pluginfetch.FromDir(dir, staging)
	if err != nil {
		return nil, pluginfetch.Fetched{}, err
	}
	data, err := os.ReadFile(filepath.Join(staging, "plugin.yaml"))
	if err != nil {
		return nil, pluginfetch.Fetched{}, fmt.Errorf("plugin update: read rendered manifest: %w", err)
	}
	return data, fetched, nil
}

func isPluginURL(s string) bool {
	s = strings.TrimSpace(s)
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "git+") || strings.HasPrefix(s, "ssh://")
}

// newStagingDir makes a staging directory nothing else will touch.
//
// ⚠️ Both call sites used a FIXED name, `.<plugin>.w17tmp`, and opened with
// `os.RemoveAll` "to clear a stale staging dir from a prior aborted run". Two
// runs staging the same plugin in one project therefore shared a directory and
// each one's opening move DELETED the other's half-fetched tree — and `w17ctl
// plugin update --all` in one terminal against an install in another is not an
// exotic pairing. No advisory lock is taken anywhere in these commands, so
// nothing upstream serialises them.
//
// A unique name also removes the reason the RemoveAll was there: a dir this
// process just created cannot hold another run's leftovers. An aborted run
// leaves its own directory behind, which is litter rather than damage, and the
// `.`-prefix keeps it out of the way.
func newStagingDir(pluginsDir, name string) (string, error) {
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		return "", fmt.Errorf("mkdir %s: %w", pluginsDir, err)
	}
	dir, err := os.MkdirTemp(pluginsDir, "."+name+".w17tmp-")
	if err != nil {
		return "", fmt.Errorf("staging dir for %s: %w", name, err)
	}
	return dir, nil
}
