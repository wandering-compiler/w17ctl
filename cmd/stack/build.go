package stack

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/wandering-compiler/w17ctl/internal/autosync"
	"github.com/wandering-compiler/w17ctl/internal/lockfile"
	plan "github.com/wandering-compiler/w17ctl/internal/plan"
	"github.com/wandering-compiler/w17ctl/internal/schema"
	"github.com/wandering-compiler/w17ctl/internal/snapstore"
	"github.com/wandering-compiler/w17ctl/internal/storageclient"

	codegen "github.com/wandering-compiler/w17ctl/internal/codegen"
	"github.com/wandering-compiler/w17ctl/internal/core"
	"github.com/wandering-compiler/w17ctl/internal/devconfig"
	"github.com/wandering-compiler/w17ctl/internal/docker"
	"github.com/wandering-compiler/w17ctl/internal/localtarget"
	"github.com/wandering-compiler/w17ctl/internal/protoscan"
	"github.com/wandering-compiler/w17ctl/internal/reconcile"
	"github.com/wandering-compiler/w17ctl/internal/remotecompose"
	"github.com/wandering-compiler/sdk/go/tooling/migrate"
	"github.com/wandering-compiler/sdk/go/tooling/migrate/factory"

	"github.com/wandering-compiler/w17ctl/internal/gofmtc"
)

// BuildCmd is `w17ctl stack build` — compile + build images, then **dev
// diff-apply**: bring the
// developer's local stores up to the current branch proto by applying
// checkpoint→current directly, persisting no migration. No `up`.
//
// The dev diff-apply step runs only when both `--proto` and `--target`
// are supplied (the local store DSNs to apply to) — otherwise build is
// image-only and prints a one-line skip note. Zero-flag auto-resolution
// of protos + local DSNs from the running stack is a documented
// follow-up; today the explicit flags mirror `migrate generate`.
type BuildCmd struct {
	Services []string `arg:"" optional:"" help:"Services to build; empty = the whole stack."`

	Protos          []string `name:"proto" short:"p" placeholder:"PROTO" help:"Model proto file(s) to compile into the current IR for dev diff-apply. Repeatable. Empty = auto-discover the model protos (those declaring (w17.db.table)) under the project's proto dir."`
	Imports         []string `name:"import" short:"I" placeholder:"DIR" help:"IGNORED — the console compiles the IR and resolves imports from the uploaded proto tree. Kept so existing scripts do not break; it warns."`
	Targets         []string `name:"target" short:"t" placeholder:"CONN=DSN" help:"Local store target(s) to dev diff-apply to, <connection>=<dsn>. Repeatable. Empty = auto-resolved from the lock's connections + the host ports 'stack up' published."`
	Project         string   `name:"project" placeholder:"ID" env:"W17_PROJECT_ID" help:"Project id. Empty = read from the current project's lock."`
	CompilerVersion string   `name:"compiler-version" placeholder:"VER" default:"dev" help:"Compiler version pinned into the advanced checkpoint."`
	By              string   `name:"by" placeholder:"ACTOR" help:"Actor stamp (checkpoint user_id). Empty = local OS user."`
	Console         string   `name:"console" placeholder:"grpcs://HOST:PORT" env:"W17_CONSOLE_ADDR,CONSOLE_STORAGE_ADDR" help:"Console storage endpoint (holds the checkpoints). Defaults to the logged-in console (w17ctl login), else the compiled-in default."`
	Reconcile       bool     `name:"reconcile" help:"Force the branch-switch reconcile even when the project's autosync mode is off, or with --target. (When on — the default — reconcile already runs on an initiative change with no --target.)"`
	NoCodegen       bool     `name:"no-codegen" help:"Skip the codegen step (assume the generated code is already current). By default 'stack build' runs codegen first so the images compile against fresh generated code."`
	Lossy           string   `name:"lossy" default:"refuse" help:"What to do when the sync would DESTROY data (drop a table or column, retype one): refuse | apply | snapshot. snapshot takes one of the affected stores first."`
	NoSnapshot      bool     `name:"no-snapshot" help:"On a branch switch, do NOT snapshot the outgoing branch. ⛔ DESTRUCTIVE: with no snapshot to restore, the stores are WIPED and rebuilt from empty, so what is in them RIGHT NOW is lost too — not just the outgoing branch's history. Use it when the stores are empty or you do not want their contents."`
	CacheCap        string   `name:"cache-cap" placeholder:"SIZE" env:"W17_CACHE_CAP" help:"Ceiling for THIS project's build cache (default 1GB). Set W17_CACHE_CAP on the machine to change it for EVERY project at once — the only level that bounds a DISK rather than a project, since twenty workspaces times any per-project number is a product and not a limit. The default is deliberately BELOW one build's worth (measured: 1.6GB of records per build on a clean checkout), so expect a cold Go compile; raise it when one project needs a warm loop and the disk can afford it. The project builds on its own buildx builder, so the cap touches no other project's cache. ⚠️ A builder that ALREADY exists keeps the GC policy it was created with — the explicit prune after each build uses this value, but the baked ceiling only changes when the builder is removed (docker buildx rm w17-<project>)."`
	NoReclaim       bool     `name:"no-reclaim" help:"Keep the untagged images this build orphans. By default a local build removes them — scoped to THIS compose project by label, never the daemon's other projects — because a rebuild replaces each image's tag and the layers the old tag pointed at are otherwise kept forever. Volumes and the build cache are never touched either way."`
	CompileOnly     bool     `name:"compile-only" help:"Only check that every generated bundle compiles: each through its own Dockerfile, up to its Go build stage (on the SDK build image the deploy builds on), with nothing exported — no image, no push, no store touched, no schema sync. Every bundle is compiled and the failures are reported together with the compiler's lines. The generated CI runs it before the e2e suite."`
	NoBuild         bool     `name:"no-build" help:"Skip building images and sync the local database only. The schema sync and the image build are independent steps that happen to share this command; with this flag the sync needs no Docker daemon, no build context and no compose file at all. Use it when you changed a proto and want the database to match."`
	modeFlags

	// cc is the compose control reconcile's Quiesce uses to stop non-store
	// services. Set to the remote runner in remote mode (Run); nil ⇒
	// buildReconcileDeps defaults to the local daemon.
	cc composeCtl

	// root pins the project directory instead of discovering it from the
	// working directory. Set by SyncStores, whose caller already knows which
	// project it is running and does not necessarily stand in it.
	root string

	// ephemeralStores marks a throwaway stack (see SyncStores): the stores live
	// only as long as the command that made them, so the branch-switch
	// reconcile has nothing to preserve and no business running.
	ephemeralStores bool
}

// runCodegenFn regenerates all derived code (the codegen step `stack
// build` runs before compiling images). A package var so the build's
// tests can stub it. Force overwrites the existing git-ignored generated
// tree; CodegenCmd resolves its own console address from the lock/env.
var runCodegenFn = func() error {
	return codegen.Run("", true, false, string(gofmtc.ModeEmbedded), codegen.DefaultRetries, "")
}

func (c *BuildCmd) Run() error {
	root := c.root
	if root == "" {
		var err error
		if root, err = core.FindProjectRoot(); err != nil {
			return err
		}
	}
	// Regenerate code so the images compile against fresh generated code
	// (codegen is deterministic — a no-op in effect when the proto is
	// unchanged). `codegen` also stays a standalone command for the
	// proto-only / no-build edits. --no-codegen skips it.
	if !c.NoCodegen {
		if err := runCodegenFn(); err != nil {
			return fmt.Errorf("stack build: codegen: %w", err)
		}
	}

	if c.CompileOnly {
		return c.compileOnly(root)
	}

	// Resolve the mode. Remote build pushes the freshly-generated tree to
	// the server and compiles there (remote-local, fast incremental); the
	// dev diff-apply then runs against the REMOTE stores through a
	// transient DB tunnel. The diff-apply TAIL is identical for
	// both modes — only the image build + DB reachability differ.
	mode, cfg, err := c.resolveMode(root)
	if err != nil {
		return err
	}
	// applyWrap runs the dev diff-apply with the stores reachable. Local:
	// pass-through (already local). Remote: image build over SSH + wrap the
	// apply in a transient DB tunnel.
	applyWrap := func(fn func() error) error { return fn() }
	if mode == devconfig.ModeRemote {
		name, err := projectNameFromLock(root)
		if err != nil {
			return err
		}
		tgt, err := c.resolveRemote(cfg, root, name)
		if err != nil {
			return err
		}
		if err := syncTree(root, tgt, name); err != nil {
			return fmt.Errorf("stack build: rsync: %w", err)
		}
		if err := remotecompose.Run(tgt.Runner, nil, append([]string{"build"}, c.Services...)...); err != nil {
			return fmt.Errorf("stack build: remote compose build: %w", err)
		}
		// Same resolution as the local path below, and for the same reason: a
		// duplicate registry entry would otherwise tunnel to ANOTHER project's
		// stores here while the local path resolved correctly.
		var ports map[string]int
		_, p, pnote, perr := cfg.ResolveProject(lockProjectName(root), root)
		if pnote != "" {
			fmt.Fprintf(core.Stdout, "stack build: %s\n", pnote)
		}
		if perr != nil {
			return fmt.Errorf("stack build: %w", perr)
		}
		if p != nil {
			ports = p.Ports
		}
		applyWrap = func(fn func() error) error { return withRemoteDB(name, tgt.Dest, ports, fn) }
		// Reconcile's Quiesce must stop the REMOTE non-store services (over
		// SSH), not local ones.
		c.cc = remoteComposeCtl(tgt.Runner)
	} else if !c.NoBuild {
		// Build on THIS project's own buildx builder, so its cache is its own
		// and can be capped without touching anybody else's.
		//
		// The shared builder cannot say whose cache is whose — a cache record
		// carries no owner and `buildx prune` has no label filter — and the
		// gigabytes in it are per-project anyway (the context upload, the
		// `COPY . .` layer, the `go build` exec mount). What sharing buys is the
		// base-image layers, tens of megabytes. See docker.EnsureBuilder.
		//
		// Empty name means it could not be had (older buildx, no
		// docker-container driver, --no-reclaim). Then this builds exactly as it
		// always did, on the default builder, and the summary says the cache is
		// shared rather than pretending otherwise.
		var builder string
		if !c.NoReclaim {
			builder = docker.EnsureBuilder(root, projectForBuilder(root), c.cacheCap())
		}
		// A sandbox whose build context the project lacks is left out with a
		// named reason rather than failing every other service's build.
		services := c.Services
		if len(services) == 0 {
			services = skipSandboxes(root, nil, skipForBuild)
		}
		if err := docker.RunComposeEnvFn(root, docker.BuilderEnv(builder),
			append(append(docker.FileArgs(root), "build"), services...)...); err != nil {
			return fmt.Errorf("stack build: compose build: %w", err)
		}
		// Reclaim what this build just orphaned.
		//
		// A generated compose stanza carries `build:` with no `image:`, so
		// compose names each image `<project>-<service>` and a rebuild REPLACES
		// that tag. The layers the old tag pointed at survive as an untagged
		// image nothing references, and nothing reclaims them — build daily and
		// that is daily disk growth.
		//
		// LOCAL ONLY, and not in the remote branch above: the images that went
		// stale there are on somebody else's host, and a prune aimed over SSH
		// from a build command is a bigger decision than this one.
		//
		// Never fatal. The build succeeded; the tidying is not a reason to fail
		// it, and ReclaimAfterBuild returns an empty report rather than an error
		// precisely so this call site cannot turn housekeeping into an outage.
		if !c.NoReclaim {
			if line := docker.ReclaimAfterBuild(root, builder, c.cacheCap()).Line(); line != "" {
				fmt.Fprintln(core.Stdout, line)
			}
		}
		// The build replaced IMAGES, not containers: a running service keeps
		// the image and the environment it started with. A changed `.env` is
		// the case nobody suspects — the rebuilt service reads like a fresh
		// one and still answers with the old value — so say once what picks
		// both up. Only when something runs; a failed lookup says nothing.
		if running, err := composeRunningFn(root); err == nil && len(running) > 0 {
			fmt.Fprintln(core.Stdout, recreateHint)
		}
	}
	// --no-build stops HERE and falls through to the diff-apply. The two steps
	// are independent and only share a command: building images has nothing to
	// do with reconciling a schema, and a consumer who asked for the second
	// could not reach it because the first failed on a compose file that was
	// none of w17's business. Reported as the half that mattered most of the
	// three they asked for.

	return c.diffApplyTail(root, applyWrap)
}

// describeLockIfPresent reads the lock's projection (core.DescribeLockIfPresent);
// a variable so this package's tests, which run with a lock and no console,
// can stand in for it.
var describeLockIfPresent = core.DescribeLockIfPresent

// recreateHint is what a local build prints while the stack runs.
const recreateHint = "stack build: the running containers keep the image and the .env they started with — run 'w17ctl stack up' to recreate them (a changed .env needs it too)"

// diffApplyTail resolves the dev-diff-apply inputs (model protos + local
// store targets, both auto-resolved so the zero-flag build just works) and
// applies the current schema through applyWrap — the DB-reachability
// wrapper (a no-op locally, a transient tunnel remotely). It short-circuits
// with a skip note when there is nothing to apply, WITHOUT opening a tunnel.
func (c *BuildCmd) diffApplyTail(root string, applyWrap func(func() error) error) error {
	protos, imports, cleanup, err := c.resolveProtos(root)
	if err != nil {
		return err
	}
	defer cleanup()
	if len(protos) == 0 {
		fmt.Fprintln(core.Stdout, "stack build: images built; dev diff-apply skipped (no model protos found under the proto dir; pass --proto)")
		return nil
	}
	specs, err := c.ResolveTargets(root)
	if err != nil {
		return err
	}
	if len(specs) == 0 {
		fmt.Fprintln(core.Stdout, "stack build: images built; dev diff-apply skipped (no resolvable local store targets — run 'stack up' first, or pass --target)")
		return nil
	}
	if err := c.refuseStoppedStores(root); err != nil {
		return err
	}
	return applyWrap(func() error { return c.devDiffApply(root, specs, protos, imports) })
}

// refuseStoppedStores stops a local build whose stores are not running,
// before anything is quiesced, dumped or wiped.
//
// `stack build` never starts a store; `stack up` does (the stores first, with
// --wait, then this same sync). A build over a stack that was taken down — or
// deleted, volumes and all — used to reach the branch-switch reconcile anyway.
// There the snapshot failed for want of a container to dump in, and the
// refusal said the stores "still hold" the outgoing branch's data, which for a
// deleted stack is not true; its other way on, --no-snapshot, then failed to
// wipe a database that was not there to connect to. Neither named the command
// that works. Without a switch the diff-apply failed on the same connection.
//
// Local stacks only, and only the stores the lock names that the compose file
// declares (UpCmd.storesFirst): a --target build names stores that are not
// this compose project's, a throwaway stack's stores are its caller's, and a
// remote stack is not on this daemon. A daemon that cannot answer leaves the
// build to report what it meets, as before.
func (c *BuildCmd) refuseStoppedStores(root string) error {
	if c.cc.listServices != nil || c.ephemeralStores || len(c.Targets) > 0 {
		return nil
	}
	stores := (&UpCmd{}).storesFirst(root, nil)
	if len(stores) == 0 {
		return nil
	}
	running, err := composeRunningFn(root)
	if err != nil {
		return nil
	}
	live := make(map[string]bool, len(running))
	for _, r := range running {
		live[r] = true
	}
	var down []string
	for _, s := range stores {
		if !live[s] {
			down = append(down, s)
		}
	}
	if len(down) == 0 {
		return nil
	}
	return fmt.Errorf("stack build: the store(s) %s are not running, so there is nothing to sync, snapshot or wipe — nothing was changed\n"+
		"  why: `stack build` builds images and syncs the stores that run; it does not start them\n"+
		"  fix: `w17ctl stack up` — it starts the stores first and runs this same sync against them (a branch switch is "+
		"reconciled there; a store whose volume was removed starts empty), then the rest of the stack",
		strings.Join(down, ", "))
}

// resolveProtos returns the model protos + import paths for the IR
// build: explicit --proto wins; otherwise it auto-discovers the model
// protos (the `.proto` files under the project's proto dir that declare
// a `(w17.db.table)` — query/mutation/service protos don't) and stages
// the embedded w17 vocabulary as an import so the build resolves
// `w17/*.proto` standalone. The returned cleanup removes the staged
// vocab (no-op for the explicit path).
func (c *BuildCmd) resolveProtos(root string) (protos, imports []string, cleanup func(), err error) {
	cleanup = func() {}
	if len(c.Protos) > 0 {
		return c.Protos, c.Imports, cleanup, nil
	}
	// proto dir from the console's lock projection: a lock-less project falls
	// back to the conventional "proto"; a lock the console cannot read is the
	// error, never a silent fallback (DescribeLockIfPresent).
	protoDir := "proto"
	view, err := describeLockIfPresent(c.Console)
	if err != nil {
		return nil, nil, cleanup, fmt.Errorf("stack build: %w", err)
	}
	if view.GetProtoDir() != "" {
		protoDir = view.GetProtoDir()
	}
	base := filepath.Join(root, protoDir)
	models, modules, err := protoscan.DiscoverModelProtos(base)
	if err != nil {
		return nil, nil, cleanup, fmt.Errorf("stack build: discover model protos: %w", err)
	}
	if len(models) == 0 {
		return nil, nil, cleanup, nil
	}
	// Connection-declaring modules ride along: the IR build resolves every
	// `(w17.field).upload.connection` against the registry it assembles from
	// the files it is handed, and a KV/LOCAL_FS module declares no table, so
	// the model walk alone leaves its connection looking undeclared. Appended
	// AFTER the emptiness check so they can never make a table-less project
	// diff-apply an empty schema.
	models = append(models, modules...)
	// ⚠️ No vocabulary is staged here any more, and no import roots are
	// computed, because the CONSOLE resolves both.
	//
	// The IR compile moved server-side (`CompileIR`): the client uploads the
	// project's proto tree and the console loads `w17/*.proto` from its own
	// proto root — `schema.compileIRBytesViaConsole` says so in as many words,
	// and ignores the `imports` argument entirely. What was left behind was
	// the client extracting 576 KB of embedded vocabulary to a temp directory
	// on every run, to build a list nothing read.
	return models, nil, cleanup, nil
}

// restoreFlags are the flags the printed restore command needs to reach the
// same stores and the same console THIS run was pointed at.
//
// A line telling you to run a command has to work when you run it. A sync
// driven with `--target` is talking to a database the dev registry does not
// know about, so a bare `db snapshot activate <name>` answers "no resolvable
// local store targets" — the second way this same line has sent somebody
// somewhere that does not work.
func (c *BuildCmd) restoreFlags() string {
	var b strings.Builder
	for _, t := range c.Targets {
		fmt.Fprintf(&b, " --target %s", t)
	}
	if c.Console != "" {
		fmt.Fprintf(&b, " --console %s", c.Console)
	}
	return b.String()
}

// schemaHashOf is the hash the checkpoint will carry once this sync lands —
// the same one adoptCheckpoint records, so a savepoint's "way back from" and
// the initiative's later "current" are the same string or the match never
// fires.
func schemaHashOf(currentBytes []byte) string {
	sum := sha256.Sum256(currentBytes)
	return hex.EncodeToString(sum[:])
}

// checkpointLockHash is the schema lineage a savepoint taken right now
// belongs to — the checkpoint's own hash, read BEFORE this sync advances it.
//
// Empty when the console cannot be reached or the initiative has no
// checkpoint yet. A savepoint carrying no hash is still a savepoint; the
// listing says so rather than showing an empty slot, and `activate` simply
// cannot check it matches.
func checkpointLockHash(sc *storageclient.StorageClients, project, actor, initiative string) string {
	ckpt, err := sc.GetCheckpoint(project, actor, initiative)
	if err != nil || ckpt == nil {
		return ""
	}
	return ckpt.GetLockHash()
}

// lossyMode validates --lossy. An unknown value is refused rather than
// treated as the default: a typo in the flag that meant "apply" would
// otherwise silently refuse, and one that meant "refuse" would silently
// destroy.
func (c *BuildCmd) lossyMode() (string, error) {
	switch c.Lossy {
	case "", plan.LossyRefuse:
		return plan.LossyRefuse, nil
	case plan.LossyApply, plan.LossySnapshot:
		return c.Lossy, nil
	default:
		return "", fmt.Errorf("stack build: --lossy=%q is not one of: %s", c.Lossy, plan.ValidLossyModes())
	}
}

// snapshotFn snapshots the named stores before a destructive sync, into the
// same branch-scoped store `db snapshot` and the branch-switch reconcile use —
// so what it keeps is restorable by a command that already exists.
func (c *BuildCmd) snapshotFn(root string, specs []factory.TargetSpec, initiative, schemaHash string) func([]string, []byte) error {
	return func(conns []string, record []byte) error {
		wanted := map[string]bool{}
		for _, c := range conns {
			wanted[c] = true
		}
		var mine []factory.TargetSpec
		for _, s := range specs {
			if wanted[s.Connection] {
				mine = append(mine, s)
			}
		}
		snapConns, skipped, err := SnapshotConns(mine)
		if err != nil {
			return err
		}
		for _, s := range skipped {
			fmt.Fprintf(core.Stdout, "stack build: snapshot skipping store %s\n", s)
		}
		if len(snapConns) == 0 {
			return fmt.Errorf("none of the stores that would lose data can be snapshotted (%s)", strings.Join(conns, ", "))
		}
		name := "before-lossy-sync-" + time.Now().UTC().Format("20060102T150405Z")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		// The schema this savepoint belongs to, so `db snapshot activate` can
		// warn when it is put back onto a different one. Empty was what
		// produced a listing reading `(schema )` — an empty slot nobody could
		// tell from a lost value.
		//
		// It is the schema the database holds NOW, i.e. the checkpoint BEFORE
		// this sync advances it: the snapshot is of what is there, not of
		// what is about to be.
		// `undoes` is where this sync is GOING, so the savepoint knows which
		// change it is the way back from. Without it the consistency guard
		// refuses the return trip: the schema has moved by then, which is the
		// whole reason the savepoint was taken.
		//
		// "Where it is going" is the hash of the bytes the checkpoint will
		// actually be advanced to — `record`, which is the console's
		// checkpoint when it sent one, not necessarily the head this run
		// compiled. A sync that will not advance (nil record) is going
		// nowhere: no return-trip pin.
		undoes := ""
		if record != nil {
			undoes = schemaHashOf(record)
		}
		if err := snapstore.New(root).SaveNamedUndoing(ctx, initiative, name, schemaHash, undoes, snapConns); err != nil {
			// A snapshot is taken by the database's OWN client tools, and a
			// machine without them cannot take one. Said plainly, because the
			// raw failure is `exec: "pg_dump": executable file not found` —
			// which reads like a bug in w17 rather than a missing package,
			// and arrives at the moment somebody chose the careful option.
			if strings.Contains(err.Error(), "executable file not found") {
				return fmt.Errorf("%w\n\n"+
					"  why: a snapshot is taken with the database's own client tools (pg_dump /\n"+
					"       mysqldump), and this machine does not have them\n"+
					"  fix: install them, or choose --lossy=apply having decided the data can go", err)
			}
			return err
		}
		// The verb is `activate`, and getting it wrong here costs more than
		// anywhere else: this line is read by somebody who has just destroyed
		// data and is copying the command out of it. `restore` was refused
		// with "unexpected argument", at the one moment nobody goes looking
		// through --help.
		fmt.Fprintf(core.Stdout, "stack build: snapshot %q taken before applying (put it back: w17ctl db snapshot activate %s%s)\n",
			name, name, c.restoreFlags())
		return nil
	}
}

// SyncStores reconciles the given stores to the project's protos, through the
// console — the whole of `stack build --no-build`, with the targets supplied
// rather than resolved.
//
// Exported for `w17ctl test`, whose stack publishes its stores on ports it
// allocates itself, so the addresses are known to the caller and to nobody
// else. The reconcile is otherwise identical: compile the protos, ask the
// console for the plan against what those databases HOLD, apply it.
//
// ⛔ Except for the BRANCH-switch reconcile, which is skipped here. These stores
// were created by the suite seconds ago and are destroyed when it finishes:
// there is no outgoing branch's data in them to snapshot, and no incoming
// branch's to restore. Running it anyway did both against the developer's
// LONG-LIVED stack — it snapshotted a store the suite had just created on
// behalf of whatever branch the last real build recorded, and when no snapshot
// for the current branch existed it "built fresh" through the repo's own
// compose, reaching for `<workspace>-app-gateway:latest` from inside an ephemeral
// project. The snapshot guard caught the other half and said so:
//
//	snapstore Save catalog-postgres: the store holds N object(s) but its dump
//	carries none — the dump reached a DIFFERENT database than the one this
//	store names
//
// which was true, and the reason is here rather than there.
func SyncStores(root, console string, targets []factory.TargetSpec) error {
	cmd := &BuildCmd{NoBuild: true, NoCodegen: true, Console: console, root: root, ephemeralStores: true}
	for _, t := range targets {
		cmd.Targets = append(cmd.Targets, t.Connection+"="+t.DSN)
	}
	return syncStoresRunFn(cmd)
}

// syncStoresRunFn is the seam the test substitutes: what is worth pinning is the
// command SyncStores constructs, and running it for real needs a console, a
// compose stack and a git branch.
var syncStoresRunFn = func(c *BuildCmd) error { return c.Run() }

// publishedPortsFn is the seam the tests substitute: what is worth pinning is the
// DECISION made with compose's answer, and producing a real one needs a stack.
var publishedPortsFn = localtarget.PublishedPorts

// ResolveTargets returns the dev-diff-apply targets: explicit --target
// wins; otherwise they are auto-resolved from the lock's connections +
// the dev-machine port allocation (the same ports `stack up` publishes).
// Skipped connections are reported so the dev sees why a store was left
// untouched.
func (c *BuildCmd) ResolveTargets(root string) ([]factory.TargetSpec, error) {
	if len(c.Targets) > 0 {
		specs, err := factory.ParseTargets(c.Targets)
		if err != nil {
			return nil, fmt.Errorf("stack build: %w", err)
		}
		return specs, nil
	}
	cfg, err := core.LoadDevConfigFn()
	if err != nil {
		return nil, fmt.Errorf("stack build: load dev config: %w", err)
	}
	// By the lock's own `project:` first, not by path. The registry is keyed by
	// NAME and was being asked by PATH, so two entries on one directory gave a
	// different answer per run (map iteration) — and each entry carries its own
	// published store ports, so a dump reached another workspace's database on
	// the same machine.
	projName, p, pnote, rerr := cfg.ResolveProject(lockProjectName(root), root)
	if pnote != "" {
		fmt.Fprintf(core.Stdout, "stack build: %s\n", pnote)
	}
	if rerr != nil {
		return nil, fmt.Errorf("stack build: %w", rerr)
	}
	// Connection names from the console's lock projection: a lock-less project
	// yields no auto-resolved targets; an unreadable lock is the error.
	var connNames []string
	view, err := describeLockIfPresent(c.Console)
	if err != nil {
		return nil, fmt.Errorf("stack build: %w", err)
	}
	for _, conn := range view.GetConnections() {
		connNames = append(connNames, conn.GetName())
	}
	// What compose publishes NOW beats what this machine's config remembers —
	// see localtarget.ResolveLive for why the memory was the remaining half of
	// a consumer.
	published, asked := publishedPortsFn(root)
	specs, skipped := resolveLocalTargetsWith(connNames, p, published, asked)
	for _, s := range skipped {
		fmt.Fprintf(core.Stdout, "stack build: skipping store %s\n", s)
	}
	// Say WHICH project and WHICH port each store resolved to: when several
	// registry entries answer differently, the commands must say which answer
	// they took.
	for _, sp := range specs {
		fmt.Fprintf(core.Stdout, "stack build: store %s → %s (project %s)\n",
			sp.Connection, redactDSN(sp.DSN), projName)
	}
	return specs, nil
}

// lockProjectName reads `project:` out of the checkout's lock, or "" when there
// is no lock yet. Best-effort on purpose: a project that has not been init'd has
// no name to prefer, and the path fallback still applies.
func lockProjectName(root string) string {
	lf, err := lockfile.Load(filepath.Join(root, "w17", "lock.yaml"))
	if err != nil || lf == nil {
		return ""
	}
	return lf.Project
}

// redactDSN keeps host and port — the two things the messages above exist to
// name — and drops the credentials.
func redactDSN(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil || u.Host == "" {
		return "(unparseable DSN)"
	}
	return u.Scheme + "://" + u.Host + u.Path
}

// reconcileHere decides whether this build runs the branch-switch reconcile:
// when the mode resolved a branch source or --reconcile forces it — and not
// on stores the reconcile has no business in, each said in a line:
//
//   - stores a caller created and will throw away (ephemeralStores, SyncStores);
//   - stores named with --target. The reconcile stops every service of the
//     project's stack, snapshots, and on an initiative with no snapshot wipes
//     and rebuilds; a build that names its stores asked for those stores to be
//     synced, not for the stack to be reconciled — and its own checkout's
//     record of the last branch built says nothing about what they hold.
//     A checkout other than the one the registry holds the project's stores
//     for (another worktree) reaches them ONLY this way: without --target,
//     ResolveTargets refuses it before any store is touched. --target was how
//     a second worktree's stale record of the last branch built read as a
//     switch and wiped the registered checkout's databases.
//
// --reconcile still forces it with --target.
func (c *BuildCmd) reconcileHere(branchFn func() string) bool {
	if (branchFn == nil && !c.Reconcile) || c.ephemeralStores {
		return false
	}
	if c.Reconcile {
		return true
	}
	if len(c.Targets) > 0 {
		fmt.Fprintln(core.Stdout, "stack build: --target names the stores, so the branch-switch reconcile does not run (--reconcile runs it)")
		return false
	}
	return true
}

// devDiffApply runs the checkpoint→current dev diff against the local
// stores and advances the checkpoint.
func (c *BuildCmd) devDiffApply(root string, specs []factory.TargetSpec, protos, imports []string) error {
	project, err := storageclient.ResolveProjectID(c.Project)
	if err != nil {
		return err
	}
	// Resolve the initiative (the checkpoint + snapshot scope) and whether
	// to reconcile, from the workflow mode + state (no flag). branchFn==nil
	// ⇒ manual mode with no active initiative: a single "default"
	// initiative, no branch-switch reconcile (just keep diff-applying).
	initiative, branchFn, err := autosync.ResolveActiveInitiative(root)
	if err != nil {
		return err
	}
	actor := c.By
	if actor == "" {
		actor = storageclient.SelfActor()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120e9)
	defer cancel()
	currentBytes, err := schema.LoadIRBytes(ctx, protos, imports, c.Console)
	if err != nil {
		return fmt.Errorf("stack build: load current schema: %w", err)
	}

	applierFor := factory.FromTargets(specs)

	// Branch-switch reconcile: snapshot the outgoing initiative + restore/
	// rebuild the incoming one BEFORE the diff-apply converges to the
	// current proto. Runs when the mode resolved a branch source
	// (branch-driven, or explicit --initiative) or --reconcile forces it.
	// A no-op when the initiative is unchanged since the last build.
	if c.reconcileHere(branchFn) {
		bf := branchFn
		if bf == nil {
			bf = storageclient.GitCurrentBranchFn // --reconcile forced in manual no-flag mode
		}
		deps, derr := buildReconcileDeps(root, c.cc, bf, currentBytes, applierFor, specs, c.Console)
		if derr != nil {
			return fmt.Errorf("stack build: reconcile setup: %w", derr)
		}
		deps.SkipSnapshot = c.NoSnapshot
		outcome, rerr := reconcile.Run(ctx, deps)
		if rerr != nil {
			return fmt.Errorf("stack build: reconcile: %w", rerr)
		}
		// The hatch leaves its trace in the line that reports the result,
		// not only in the line that took it — the pattern a consumer named on
		// --allow-stale-pins ("3 lock(s)" instead of 4): output that looks
		// like a clean run is how a person keeps taking a hatch they have
		// forgotten they opted into.
		if outcome.Unsnapshotted != "" {
			fmt.Fprintf(core.Stdout, "stack build: reconciled WITHOUT a snapshot of %q — its dev data is no longer recoverable\n", outcome.Unsnapshotted)
		}
	}

	sc, err := storageclient.DialStorageFn(c.Console)
	if err != nil {
		return err
	}
	defer sc.Close()

	mode, err := c.lossyMode()
	if err != nil {
		return err
	}
	logf := func(format string, args ...any) { fmt.Fprintf(core.Stdout, format+"\n", args...) }
	recorded, err := runDevDiffApplyLossy(sc, project, actor, initiative, currentBytes, applierFor,
		specConnections(specs), c.CompilerVersion, logf, mode,
		c.snapshotFn(root, specs, initiative,
			checkpointLockHash(sc, project, actor, initiative)), c.ephemeralStores)
	if err != nil {
		return fmt.Errorf("stack build: dev diff-apply: %w", err)
	}
	fmt.Fprintf(core.Stdout, "stack build: dev diff-apply complete (%s/%s, %s)\n", initiative, actor, recorded)

	// Declared roles are applied with the schema, not with the data. They
	// only ever reached a local database through the reconcile's fresh arm,
	// which a first build never takes — so a declared bootstrap role simply
	// did not exist locally, and `first_user` spent its one chance on an
	// account it could not grant. See seedDeclaredRoles.
	//
	// After the diff-apply, because that is what creates the tables the seed
	// writes into: reconcile runs BEFORE it.
	if err := seedDeclaredRoles(ctx, root, currentBytes, specs, c.Console, logf); err != nil {
		return fmt.Errorf("stack build: seed declared roles: %w", err)
	}
	return nil
}

// runDevDiffApply is the dev DB lifecycle's per-build orchestration,
// extracted so it can be tested against a fake checkpoint store +
// applier:
//
//  1. read the stored checkpoint as the diff BASE (nil for a brand-new
//     initiative → full create);
//  2. devDiffApply(base → current): log destructive changes (compat over
//     the API), plan with the same engine review uses (planner over the
//     API), apply to the local stores;
//  3. advance the checkpoint to `current` ONLY on a clean apply (a
//     failed apply leaves the checkpoint at the last good state, so the
//     next build re-attempts the same diff).
func runDevDiffApply(sc *storageclient.StorageClients, project, actor, initiative string, currentBytes []byte, applierFor migrate.ApplierFor, conns []string, compilerVersion string, logf func(string, ...any)) error {
	_, err := runDevDiffApplyLossy(sc, project, actor, initiative, currentBytes, applierFor, conns, compilerVersion, logf, plan.LossyApply, nil, false)
	return err
}

// runDevDiffApplyLossy is runDevDiffApply with the answer to a destructive
// plan, and the snapshot to take when the answer is to keep what it removes.
func runDevDiffApplyLossy(sc *storageclient.StorageClients, project, actor, initiative string, currentBytes []byte, applierFor migrate.ApplierFor, conns []string, compilerVersion string, logf func(string, ...any), lossyMode string, snapshot func([]string, []byte) error, throwaway bool) (string, error) {
	// The checkpoint the console records carries the compiler that produced
	// it, and an empty one is refused by the column's own constraint. The
	// flag's default fills this in for a command line; a caller that BUILDS a
	// BuildCmd (`stack up`'s sync, `w17ctl test`'s) gets the zero value, and
	// the sync then failed after applying — the database changed, the record
	// of it refused. Defaulted here so no constructor can forget.
	if compilerVersion == "" {
		compilerVersion = "dev"
	}
	// The checkpoint IR is the diff base for ONE kind of store only.
	//
	// Every store this client can read is planned from what it HOLDS (the
	// live database, since rc.40). A schema-ful store it cannot read (MySQL,
	// SQLite) is planned from these bytes — the record of what the last sync
	// applied; before that it was planned as already converged
	// and never changed. They also feed `ClassifyCompat`, the
	// destructive-change warning. Passed through as opaque bytes (nil for a
	// brand-new initiative), never decoded.
	//
	// So advancing the checkpoint is load-bearing again (an earlier version
	// of this comment said it never was), and a THROWAWAY run (`w17ctl
	// test`: stores created seconds ago, destroyed after) must neither read
	// it nor advance it. Read, it describes the developer's long-lived
	// stores, not these — an unobservable store would be planned as an ALTER
	// of a table it does not have. Advanced, it records changes that reached
	// only the throwaway stores, and the developer's own unobservable store
	// is then planned from a record it never matched.
	var baseBytes []byte
	if !throwaway {
		ckpt, err := sc.GetCheckpoint(project, actor, initiative)
		if err != nil {
			return "", fmt.Errorf("read checkpoint: %w", err)
		}
		if ckpt != nil {
			baseBytes = ckpt.GetIrSchema()
		}
	}

	// currentBytes is the opaque compiled IR (the client never decodes it) —
	// the plan/compat RPCs + the checkpoint advance all consume it verbatim.
	ctx, cancel := context.WithTimeout(context.Background(), 120e9)
	defer cancel()
	res, err := plan.DevSync(ctx, baseBytes, currentBytes, applierFor, conns, logf, lossyMode, snapshot)
	if err != nil {
		// A sync that failed part-way hands back the record of the stores it
		// DID apply to: stored, the next sync plans
		// only what is still missing; dropped, a store this client cannot
		// read is re-planned the change it already holds and collides.
		if res != nil && !throwaway {
			if record := res.Record(currentBytes); record != nil {
				if aerr := adoptCheckpoint(sc, project, actor, initiative, record, compilerVersion); aerr != nil {
					return "", fmt.Errorf("%w\n(and recording the stores that did apply failed too: %w)", err, aerr)
				}
			}
		}
		// Nil-checkpoint "already exists": the store was bootstrapped from
		// db/init (full schema on a fresh volume) but has no dev checkpoint
		// yet, so the first diff-apply — base nil → full create — collides
		// with db/init's tables. Steer to the one w17ctl recovery instead of
		// surfacing the raw driver error.
		if len(baseBytes) == 0 && strings.Contains(err.Error(), "already exists") {
			return "", errStoreAlreadyBootstrapped(err)
		}
		return "", err
	}

	if throwaway {
		return recordedThrowaway, nil
	}
	// What to record is the console's call, not this client's: it returns
	// the checkpoint to store — the head for what was applied, the previous
	// record for every connection this run left out — and the bytes go to
	// storage unread. Recording the head instead claimed a change for a store
	// that never got it.
	//
	// An older console returns none. If this run left out a change it
	// planned, recording the head would lose that change for good, so the
	// checkpoint stays where it was and the next sync plans it again. No
	// released console plans a bucket for a connection it was not shown, so
	// against those the head is recorded as before. SyncResult.Record makes
	// that call in one place.
	record := res.Record(currentBytes)
	if record == nil {
		return recordedWithheld, nil
	}
	return recordedAdvanced, adoptCheckpoint(sc, project, actor, initiative, record, compilerVersion)
}

// What a dev sync recorded, for the line that reports it.
const (
	recordedAdvanced  = "checkpoint advanced"
	recordedThrowaway = "throwaway stores — checkpoint left as it was"
	recordedWithheld  = "checkpoint NOT advanced — a connection without a target still has changes pending"
)

// specConnections names the connections this run is pointed at, which is what
// the checkpoint guard has to inspect. The plan cannot supply them: when the
// checkpoint is already at the current schema the plan is EMPTY, and that is
// precisely the case the guard exists for.
func specConnections(specs []factory.TargetSpec) []string {
	out := make([]string, 0, len(specs))
	for _, sp := range specs {
		out = append(out, sp.Connection)
	}
	return out
}

// adoptCheckpoint records `currentBytes` as the initiative's checkpoint WITHOUT
// applying any DDL — the "the store is already at this schema" advance. Used
// after a clean dev diff-apply (the store just converged) AND by `stack reset`
// (db/init just re-created the full current schema on a fresh volume, so
// re-applying would collide). Isolating it keeps the two callers' hash + RPC
// identical.
func adoptCheckpoint(sc *storageclient.StorageClients, project, actor, initiative string, currentBytes []byte, compilerVersion string) error {
	sum := sha256.Sum256(currentBytes)
	if _, err := sc.AdvanceCheckpoint(project, actor, initiative, currentBytes, hex.EncodeToString(sum[:]), compilerVersion); err != nil {
		return fmt.Errorf("advance checkpoint: %w", err)
	}
	return nil
}

// errStoreAlreadyBootstrapped wraps the nil-checkpoint collision in an
// actionable message: the fresh volume already has the schema (db/init), the
// checkpoint (the dev-diff base) starts empty, and the two collide on the first
// build. The fix is a single w17ctl command — never a hand-run psql.
func errStoreAlreadyBootstrapped(cause error) error {
	return fmt.Errorf(`local store already has this schema but has no dev checkpoint yet — the first dev diff-apply tried to re-create it (%w)
  why: a fresh volume boots its full schema from db/init (docker-entrypoint-initdb.d);
       the dev-diff base is the console checkpoint, which starts empty — so they collide.
  fix: run 'w17ctl stack reset' — it wipes the local stores, re-applies db/init, and
       adopts the current schema as the checkpoint baseline so the next build is a no-op`, cause)
}

// cacheCap is the ceiling this project's build cache is held to.
func (c *BuildCmd) cacheCap() string {
	if strings.TrimSpace(c.CacheCap) != "" {
		return strings.TrimSpace(c.CacheCap)
	}
	return docker.DefaultCacheCap
}

// projectForBuilder names the builder after the COMPOSE project, so one name
// answers "whose builder is this" and "whose images are these" — the image
// reclaim filters on the same string. Empty when compose cannot be asked, which
// is what makes EnsureBuilder decline rather than invent a name.
func projectForBuilder(root string) string {
	return docker.ComposeProjectName(root)
}
