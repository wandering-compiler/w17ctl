package stack

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	project "github.com/wandering-compiler/w17ctl/cmd/project"

	"github.com/wandering-compiler/w17ctl/internal/autosync"
	"github.com/wandering-compiler/w17ctl/internal/core"
	"github.com/wandering-compiler/w17ctl/internal/docker"
	"github.com/wandering-compiler/w17ctl/internal/lockfile"
	"github.com/wandering-compiler/w17ctl/internal/remotecompose"

	"github.com/wandering-compiler/w17ctl/internal/devconfig"

	"golang.org/x/term"
)

// Project-management verbs folded in from the formerly-generated
// manage.sh. The compose verbs shell out to `docker compose` in the
// project root (where compose.yaml + compose.w17.yaml live); clean
// removes codegen output while preserving hand-written packages. `gen`
// is `w17ctl codegen`; the Go test suite is plain `go test ./...`.

// Cmd is the `w17ctl stack` parent — the local docker-compose
// lifecycle verbs (up / down / logs / ps / restart). `clean` stays
// top-level: it removes codegen output, not the compose stack.
type Cmd struct {
	Build   BuildCmd   `cmd:"" help:"SYNC the local dev database to the current proto (diff-apply), and build images on the way. This is how a schema change reaches a local database, empty or not — 'migrate apply' is for deployed environments."`
	Up      UpCmd      `cmd:"" help:"Bring the local compose stack (or named services) up: docker compose up -d. The stores start first and their schema is synced from the console before the rest starts (--no-sync skips both). Pass --build to rebuild images first; run 'stack build' for dev diff-apply."`
	Down    DownCmd    `cmd:"" help:"Tear the compose stack down: docker compose down. Keeps the volumes (the data) by default; --volumes drops them, asking first (type the project name) unless --yes (scripts)."`
	Reset   ResetCmd   `cmd:"" help:"Recover a tangled local dev DB: wipe the stores, re-apply db/init (current schema), and adopt it as the checkpoint baseline so the next 'stack build' is a no-op. The fix for the first-build db/init collision + any wiped-volume/checkpoint drift."`
	Logs    LogsCmd    `cmd:"" help:"Follow service logs: docker compose logs -f."`
	Ps      PsCmd      `cmd:"" help:"List the stack's containers: docker compose ps."`
	Restart RestartCmd `cmd:"" help:"Restart the stack (or named services): docker compose restart."`
	Watch   WatchCmd   `cmd:"" help:"Rebuild the project's static frontends a moment after their sources change (a one-shot build each time, no resident dev server), against a stack that is already up. Ctrl-C stops watching."`

	// Remote-mode registry + selection:
	// offload the whole stack to an SSH docker host, apps still on localhost.
	Remote  RemoteCmd   `cmd:"" help:"Manage remote docker hosts (add / list / remove) + pin this project (remote use <name>). See 'stack remote --help'."`
	Local   UseLocalCmd `cmd:"" help:"Pin THIS project back to local mode (the counterpart to 'stack remote use')."`
	SetMode SetModeCmd  `cmd:"" name:"set-mode" help:"Set the GLOBAL default stack mode (local | remote) for projects that don't pin one."`
	Bind    BindCmd     `cmd:"" help:"Choose the host interface docker publishes ports on: loopback (127.0.0.1, secure default) | public (0.0.0.0). Public+remote is guarded by a typed confirmation."`
}

// UpCmd — bring the local stack (or named services) up.
//
// Unlike a raw `docker compose up`, this drives through the
// dev-machine-local project registry (devconfig): it auto-registers the
// project, allocates it unique host ports across ALL installed projects,
// and injects those ports (plus an optional preset's extra env) into the
// compose subprocess. So two projects never collide on an exposed port
// without any .env juggling. A preset (`--preset`, or the project's
// active preset) also selects which services to start — handy to run
// just the admin binary on a weak machine.
type UpCmd struct {
	NoSync  bool   `name:"no-sync" help:"Start the containers without syncing the stores' schema from the console."`
	Console string `name:"console" placeholder:"grpcs://HOST:PORT" env:"W17_CONSOLE_ADDR,CONSOLE_STORAGE_ADDR" help:"Console address for the schema sync. Empty = the lock's."`

	Services  []string `arg:"" optional:"" help:"Services to start; overrides the preset's selection. Empty = the preset's services, or the whole stack."`
	Preset    string   `name:"preset" short:"p" help:"Run preset to apply (services + extra env). Empty = the project's active preset, if any. (-p is deprecated here: it becomes --proto in 0.4.)"`
	Build     bool     `name:"build" help:"Rebuild images before starting (docker compose up -d --build). For dev diff-apply of the proto to local stores, run 'stack build' (with --proto/--target) first."`
	NoReclaim bool     `name:"no-reclaim" help:"With --build: keep the untagged images the rebuild orphans and build on the SHARED builder instead of this project's own. See 'stack build --help'."`
	CacheCap  string   `name:"cache-cap" placeholder:"SIZE" env:"W17_CACHE_CAP" help:"With --build: ceiling for this project's build cache (default 1GB). W17_CACHE_CAP sets it machine-wide. See 'stack build --help'."`

	// The project's frontends (w17/infra.yaml frontend:): the static ones' one-shot build and watcher, the dev servers.
	Watch bool     `name:"watch" help:"After the stack is up, stay and rebuild the static frontends a moment after their sources change, until Ctrl-C. Without it 'stack up' builds them once and returns; 'stack watch' watches later."`
	Dev   []string `name:"dev" sep:"," placeholder:"FRONTEND" help:"Run these frontends' dev servers (hot reload) instead of their build or their prod image. A dev server holds the app in memory for as long as it runs."`
	modeFlags
}

func (c *UpCmd) Run() error {
	if c.Watch && len(c.Services) > 0 {
		return fmt.Errorf("stack up --watch: it builds and watches the static frontends of the whole stack — name no services, or run `w17ctl stack watch` beside a stack that is up")
	}
	root, err := core.FindProjectRoot()
	if err != nil {
		return err
	}
	cfg, err := core.LoadDevConfigFn()
	if err != nil {
		return err
	}
	name, err := project.EnsureRegistered(cfg, root)
	if err != nil {
		return err
	}
	p := cfg.Projects[name]

	// Re-sync host-port assignments so a connection / bundle added since
	// the last up is allocated a (still-unique) port.
	slots, err := project.SyncPorts(cfg, name, root)
	if err != nil {
		return err
	}
	if err := core.SaveDevConfigFn(cfg); err != nil {
		return err
	}

	// Resolve the preset: explicit flag, else the project's active one.
	presetName := c.Preset
	if presetName == "" {
		presetName = p.ActivePreset
	}
	var preset *devconfig.Preset
	if presetName != "" {
		preset = p.Presets[presetName]
		if preset == nil {
			return fmt.Errorf("project %q has no preset %q", name, presetName)
		}
		fmt.Fprintf(core.Stdout, "applying preset %q\n", presetName)
	}

	services := project.PresetServices(c.Services, preset)
	env := project.BuildUpEnv(p, preset)

	mode, err := cfg.ResolveMode(root, c.Mode)
	if err != nil {
		return err
	}
	// Inject the mode-aware host bind: remote defaults to loopback (secure —
	// only the SSH tunnel reaches it), local to 0.0.0.0 (container consumers
	// like e2e tests need it). An explicit `stack bind` wins.
	env = append(env, "W17_BIND_HOST="+devconfig.ResolveBindHost(mode, p.Bind))

	if mode == devconfig.ModeRemote {
		return c.runRemote(cfg, root, name, p, env, services)
	}
	// Local only: the images are looked up on THIS machine's daemon, and a
	// remote stack's live on the remote host.
	if len(services) == 0 {
		mode := skipForUp
		if c.Build {
			mode = skipForUpBuild
		}
		services = skipSandboxes(root, env, mode)
	}

	// Preflight: catch a foreign process holding one of the host ports we
	// are about to publish, and fail with a readable error before docker
	// even tries to bind (which would otherwise crash mid-bring-up).
	if err := preflightPorts(root, p, slots, services); err != nil {
		return err
	}
	files, cleanup, err := upFileArgs(root, slots, p.Ports)
	if err != nil {
		return err
	}
	defer cleanup()
	// The frontends: their directories made, the static ones built once
	// before the gateway that serves them starts, and the dev servers asked
	// for switched on.
	fronts, err := frontendServices(root)
	if err != nil {
		return err
	}
	profiles, scaleZero, devRuns, err := devSelection(fronts, c.Dev)
	if err != nil {
		return err
	}
	if err := ensureFrontendDirs(root, fronts); err != nil {
		return err
	}
	// Named services: the developer picked what starts, and no frontend is
	// built (or watched) behind them.
	var builds []frontendService
	var failed []string
	if len(c.Services) == 0 {
		for _, b := range servicesWithRole(fronts, frontendRoleBuild) {
			if !devRuns[b.Name] {
				builds = append(builds, b)
			}
		}
		failed = buildFrontends(root, env, files, builds)
	}
	// A dev server runs under its profile; an explicit list of services
	// (named, or what is left once missing sandboxes are skipped) must name
	// it too, or compose starts everything but the dev server asked for.
	if len(services) > 0 {
		services = append(services, devServiceNames(fronts, devRuns)...)
	}
	files = append(files, profiles...)
	upArgs := []string{"up", "-d"}
	if c.Build {
		upArgs = append(upArgs, "--build")
	}
	upArgs = append(upArgs, scaleZero...)
	args := append(append([]string{}, upArgs...), services...)
	// With --build this lands on the project's own builder, the same one
	// `stack build` uses, so a developer who only ever runs `up --build` gets the
	// bounded cache too. Without --build there is nothing to build on, and the
	// env addition would be inert.
	var builder string
	if c.Build && !c.NoReclaim {
		builder = docker.EnsureBuilder(root, docker.ComposeProjectName(root), c.cacheCap())
		env = append(env, docker.BuilderEnv(builder)...)
	}
	// The stores first, and their schema, before anything that reads a table
	// starts: a one-shot seed (`fixtures apply`) that depends on the database
	// runs as soon as the database is healthy, and on a fresh volume it found
	// no tables, because the sync below ran only after the whole `up`.
	stores := c.storesFirst(root, services)
	if len(stores) > 0 {
		if err := docker.RunComposeEnvFn(root, env, append(files, append(append(append([]string{}, upArgs...), "--wait"), stores...)...)...); err != nil {
			return err
		}
		if err := c.syncStores(); err != nil {
			return fmt.Errorf("stack up: the stores (%s) are running and nothing else was started, because the schema sync failed: %w",
				strings.Join(stores, ", "), err)
		}
	}
	if err := docker.RunComposeEnvFn(root, env, append(files, args...)...); err != nil {
		return err
	}
	// A gateway that renders a frontend's pages for bots reads the server
	// bundle at its start; `up` leaves one that was already running as it
	// was, with the bundle of an earlier build.
	restartBuilt(root, env, files, builds, failed)
	// `up --build` orphans images exactly as `stack build` does, so it reclaims
	// them the same way. Both, or the growth simply moves to whichever command
	// the developer happens to use — and `up --build` is the one an adopter
	// reaches for.
	//
	// Only the LOCAL branch: the remote path's images are on another host.
	if c.Build && !c.NoReclaim {
		if line := docker.ReclaimAfterBuild(root, builder, c.cacheCap()).Line(); line != "" {
			fmt.Fprintln(core.Stdout, line)
		}
	}
	// Without stores started first (none the lock names, or a selection
	// naming none of them), the stores sync here, after the `up`; they hold
	// whatever they held before — which, on a fresh volume, is nothing.
	//
	// This is what `<binary> schema apply` used to do from a rendered file,
	// and the file is gone: the schema a database should hold is computed
	// from the database itself against the current protos, which needs the
	// planner and therefore the console. One way into a database, and it is
	// this one.
	//
	// `--no-sync` skips it for someone who only wants the containers up —
	// and then the stale-database hint still has something to say, because
	// nothing reconciled the stores to the branch they are on.
	if err := c.syncAfterUp(root, stores); err != nil {
		return err
	}
	return c.watchAfterUp(root, env, files, builds, failed)
}

// syncAfterUp is the schema sync of a stack whose stores were not started
// (and synced) first.
func (c *UpCmd) syncAfterUp(root string, stores []string) error {
	if c.NoSync {
		if hint := autosync.StaleDBHint(root); hint != "" {
			fmt.Fprintln(core.Stdout, hint)
		}
		return nil
	}
	if len(stores) > 0 {
		return nil // synced above, before the rest started
	}
	if err := c.syncStores(); err != nil {
		return fmt.Errorf("stack up: the containers are running, but the schema sync failed: %w", err)
	}
	return nil
}

// watchAfterUp stays to rebuild the static frontends when asked to
// (--watch), and otherwise says how to: a `stack up` from a script or a
// Makefile returns, at a terminal too. Returning, a frontend whose build
// failed fails the command — the stack stays up, but a caller that reads
// only the exit code must not take a missing bundle for a built one.
func (c *UpCmd) watchAfterUp(root string, env, files []string, builds []frontendService, failed []string) error {
	if len(builds) == 0 {
		return nil
	}
	if c.Watch {
		if len(failed) > 0 {
			fmt.Fprintf(core.Stdout, "the build of %s failed — watching: the next save rebuilds it\n", strings.Join(failed, ", "))
		}
		return watchUntilInterrupted(root, env, files, builds)
	}
	if len(failed) > 0 {
		return fmt.Errorf("stack up: the stack is up, but the build of the static frontend(s) %s failed (above) — the gateway serves what their last good build left; fix it and run `w17ctl stack up --watch` (or `w17ctl stack watch`)", strings.Join(failed, ", "))
	}
	fmt.Fprintln(core.Stdout, "the static frontends are built — `w17ctl stack up --watch` (or `w17ctl stack watch`) rebuilds them when their sources change")
	return nil
}

// upFileArgs is docker.FileArgs plus, when `stack up` moved a surface to
// another host port, an override that moves the surface's address variables
// with it (devconfig.OriginOverrides). The file lives for this invocation:
// cleanup removes it.
func upFileArgs(root string, slots []devconfig.Slot, ports map[string]int) ([]string, func(), error) {
	files := docker.FileArgs(root)
	body := devconfig.OriginOverrideYAML(devconfig.OriginOverrides(root, slots, ports))
	if body == "" {
		return files, func() {}, nil
	}
	f, err := os.CreateTemp("", "w17ctl-origins-*.yaml")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = os.Remove(f.Name()) }
	if _, err := f.WriteString(body); err != nil {
		_ = f.Close()
		cleanup()
		return nil, nil, err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return nil, nil, err
	}
	return append(files, "-f", f.Name()), cleanup, nil
}

// syncStores brings the running stores' schema to the protos (stack build
// --no-build).
func (c *UpCmd) syncStores() error {
	return upSyncFn(&BuildCmd{NoBuild: true, NoCodegen: true, Console: c.Console, modeFlags: c.modeFlags})
}

// upSyncFn is the seam the tests substitute: the order of the sync against the
// compose calls is what they pin, and a real sync needs a console.
var upSyncFn = func(b *BuildCmd) error { return b.Run() }

// storesFirst names the store services `up` starts and syncs before the rest:
// the lock's connections that the compose file declares (composegen names a
// store's service after its connection). None with --no-sync, which syncs
// nothing; and when services are named, only the stores among them, so `up
// <service>` does not start a store the developer did not ask for.
func (c *UpCmd) storesFirst(root string, services []string) []string {
	if c.NoSync {
		return nil
	}
	lf, err := lockfile.Load(filepath.Join(root, "w17", "lock.yaml"))
	if err != nil || lf == nil || len(lf.Connections) == 0 {
		return nil
	}
	declared, err := composeServicesFn(root)
	if err != nil {
		return nil
	}
	want := map[string]bool{}
	for _, s := range declared {
		want[s] = true
	}
	if len(services) > 0 {
		named := map[string]bool{}
		for _, s := range services {
			named[s] = true
		}
		for s := range want {
			want[s] = named[s]
		}
	}
	var stores []string
	for _, conn := range lf.Connections {
		if want[conn.Name] {
			stores = append(stores, conn.Name)
		}
	}
	return stores
}

// runRemote brings the stack up on the resolved remote docker host: push
// the tree (rsync), `docker compose up -d` over SSH (ports publish on the
// server), then open the localhost tunnels so the dev UX is unchanged.
// Port preflight is skipped — the ports publish on the REMOTE host, and
// the local tunnel bind is checked when the forwards open.
func (c *UpCmd) runRemote(cfg *devconfig.Config, root, name string, p *devconfig.Project, env, services []string) error {
	if len(c.Dev) > 0 {
		return fmt.Errorf("stack up --dev: a frontend's dev server runs on a local stack only")
	}
	if c.Watch {
		return fmt.Errorf("stack up --watch: a static frontend is rebuilt on a local stack only")
	}
	tgt, err := c.resolveRemote(cfg, root, name)
	if err != nil {
		return err
	}
	if fronts, _ := frontendServices(root); len(fronts) > 0 {
		fmt.Fprintf(core.Stdout, "note: the project's frontends (%s) run on a local stack only — a remote stack runs its gateways with the bundle their images embed\n", docker.FrontendComposeFile)
	}
	if err := syncTree(root, tgt, name); err != nil {
		return fmt.Errorf("stack up: rsync: %w", err)
	}
	args := []string{"up", "-d"}
	if c.Build {
		args = append(args, "--build")
	}
	args = append(args, services...)
	if err := remotecompose.Run(tgt.Runner, env, args...); err != nil {
		return fmt.Errorf("stack up: remote compose: %w", err)
	}
	if err := openTunnels(name, tgt, p.Ports); err != nil {
		return fmt.Errorf("stack up: tunnels: %w", err)
	}
	if hint := autosync.StaleDBHint(root); hint != "" {
		fmt.Fprintln(core.Stdout, hint)
	}
	return nil
}

// DownCmd — tear the stack down. Keeps the volumes (the data) by default
// since 0.3; --volumes drops them (the former default, manage.sh's
// `down -v`). --keep-volumes is the old spelling of the default, accepted
// until 0.4.
//
// Dropping the volumes deletes every database the stack holds, and on a
// remote target that is a server's data, not a scratch copy. So it is never
// silent: on a terminal the project's name is typed out first, and without a
// terminal (a script, an agent) it is refused unless --yes says so.
type DownCmd struct {
	Volumes     bool `name:"volumes" help:"Drop the volumes too (docker compose down -v) — ALL the stack's data is lost. Asks for the project name first; --yes skips the question (scripts)."`
	Yes         bool `name:"yes" help:"With --volumes: drop them without asking. Without it a terminal asks for the project name, and a run without a terminal is refused."`
	KeepVolumes bool `name:"keep-volumes" hidden:"" help:"Deprecated: keeping the volumes is the default since 0.3."`
	modeFlags
}

// confirmDrop asks before the volumes go; the tests replace it.
var confirmDrop = confirmDropOnTerminal

func confirmDropOnTerminal(name, where string) error {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return fmt.Errorf("stack down --volumes drops every volume of %s (%s) — all its data; nothing was done.\n"+
			"  drop --volumes to keep the data, or add --yes to drop it without asking", name, where)
	}
	fmt.Fprintf(core.Stdout, "stack down --volumes drops every volume of %s (%s) — all its data.\ntype the project name (%s) to continue: ", name, where, name)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return fmt.Errorf("stack down: reading the confirmation: %w — nothing was done", err)
	}
	if strings.TrimSpace(line) != name {
		return fmt.Errorf("stack down: %q is not %q — nothing was done", strings.TrimSpace(line), name)
	}
	return nil
}

// dropVolumes resolves the flags into "drop the volumes?" and prints the 0.3
// transition lines: the deprecated --keep-volumes, and — when neither flag
// says what to do with the data — that it is kept now and how to drop it
// (the default flipped in 0.3; a script that relied on the old one would
// otherwise get a stale database without a word).
func (c *DownCmd) dropVolumes() (bool, error) {
	if c.KeepVolumes && c.Volumes {
		return false, fmt.Errorf("stack down: --volumes drops the data and --keep-volumes keeps it — pass one")
	}
	if c.KeepVolumes {
		core.Deprecated("`stack down --keep-volumes`", "`stack down` (keeping the volumes is the default since 0.3)")
		return false, nil
	}
	if !c.Volumes {
		fmt.Fprintln(core.Stderr, "stack down: volumes kept (the default since 0.3) — `w17ctl stack down --volumes` drops them (all the stack's data)")
	}
	return c.Volumes, nil
}

func (c *DownCmd) Run() error {
	root, err := core.FindProjectRoot()
	if err != nil {
		return err
	}
	drop, err := c.dropVolumes()
	if err != nil {
		return err
	}
	args := []string{"down"}
	if drop {
		args = append(args, "-v")
	}
	mode, cfg, err := c.resolveMode(root)
	if err != nil {
		return err
	}
	if mode == devconfig.ModeRemote {
		name, err := projectNameFromLock(root)
		if err != nil {
			return err
		}
		tgt, err := c.resolveRemote(cfg, root, name)
		if err != nil {
			return err
		}
		if drop && !c.Yes {
			if err := confirmDrop(name, "the REMOTE stack"); err != nil {
				return err
			}
		}
		// Tear the remote stack down first, then always drop the tunnels
		// (even if compose errored — a half-open tunnel is worse).
		cerr := remotecompose.Run(tgt.Runner, nil, args...)
		if terr := closeTunnels(name); terr != nil && cerr == nil {
			cerr = terr
		}
		return cerr
	}
	if drop && !c.Yes {
		name, err := projectNameFromLock(root)
		if err != nil {
			name = filepath.Base(root)
		}
		if err := confirmDrop(name, "the local stack"); err != nil {
			return err
		}
	}
	return docker.RunComposeFn(root, append(docker.FileArgs(root), args...)...)
}

// LogsCmd — follow service logs.
type LogsCmd struct {
	Services []string `arg:"" optional:"" help:"Services to tail; empty = all."`
	NoFollow bool     `name:"no-follow" help:"Print current logs and exit instead of following."`
	modeFlags
}

func (c *LogsCmd) Run() error {
	root, err := core.FindProjectRoot()
	if err != nil {
		return err
	}
	args := []string{"logs"}
	if !c.NoFollow {
		args = append(args, "-f")
	}
	args = append(args, c.Services...)
	return c.composeVerb(root, args...)
}

// composeVerb runs a context-free compose verb (logs/ps/restart) in the
// resolved mode — locally in the project root, or remote-exec over SSH.
// No rsync / tunnel changes: these verbs act on an already-running stack.
func (m modeFlags) composeVerb(root string, args ...string) error {
	mode, cfg, err := m.resolveMode(root)
	if err != nil {
		return err
	}
	if mode == devconfig.ModeRemote {
		name, err := projectNameFromLock(root)
		if err != nil {
			return err
		}
		tgt, err := m.resolveRemote(cfg, root, name)
		if err != nil {
			return err
		}
		return remotecompose.Run(tgt.Runner, nil, args...)
	}
	return docker.RunComposeFn(root, append(docker.FileArgs(root), args...)...)
}

// PsCmd — list the stack's containers.
type PsCmd struct {
	modeFlags
}

func (c *PsCmd) Run() error {
	root, err := core.FindProjectRoot()
	if err != nil {
		return err
	}
	return c.composeVerb(root, "ps")
}

// RestartCmd — restart the stack (or named services).
type RestartCmd struct {
	Services []string `arg:"" optional:"" help:"Services to restart; empty = all."`
	modeFlags
}

func (c *RestartCmd) Run() error {
	root, err := core.FindProjectRoot()
	if err != nil {
		return err
	}
	return c.composeVerb(root, append([]string{"restart"}, c.Services...)...)
}

// CleanCmd — remove codegen output (pb stubs, FE clients, the generated
// bits of each bundle) while preserving hand-written packages. The
// translation catalogs (languages_dir) stay: their msgstr lines are a
// translator's work, not output — codegen merges into them and never needs
// them gone.
type CleanCmd struct {
	Console string `name:"console" placeholder:"grpcs://HOST:PORT" env:"W17_CONSOLE_ADDR" help:"gRPC endpoint of the console (owns the lock — read for the codegen-owned paths). Optional — falls back to the console you are logged in to, then the binary's compile-time default."`
}

func (c *CleanCmd) Run() error {
	root, err := core.FindProjectRoot()
	if err != nil {
		return err
	}
	// The codegen-owned paths (+ services dir) come from the console's lock
	// projection (the client holds no lock types).
	view, err := core.DescribeLockFromRoot(c.Console, root)
	if err != nil {
		return fmt.Errorf("clean: %w", err)
	}
	servicesDir := view.GetServicesDir()
	languagesDir := view.GetLanguagesDir()
	for _, rel := range view.GetCleanPaths() {
		if languagesDir != "" && filepath.Clean(rel) == filepath.Clean(languagesDir) {
			fmt.Fprintf(core.Stdout, "kept %s (translations)\n", rel)
			continue
		}
		abs := filepath.Join(root, rel)
		if _, statErr := os.Stat(abs); statErr != nil {
			continue
		}
		if rel == servicesDir {
			cleanServicesDir(abs)
			continue
		}
		if err := os.RemoveAll(abs); err != nil {
			return fmt.Errorf("clean %s: %w", rel, err)
		}
		fmt.Fprintf(core.Stdout, "removed %s\n", rel)
	}
	return nil
}

// cleanServicesDir removes the codegen-owned children of every bundle
// under servicesDir, leaving developer-authored sub-packages standing.
// Mirrors the former manage.sh `_w17_clean_services_dir`. The codegen-
// reserved children are deleted; a bundle's src/ + the bundle dir + the
// services dir are dropped only when nothing hand-written survives
// underneath (os.Remove on a non-empty dir fails silently, like rmdir).
func cleanServicesDir(servicesDir string) {
	entries, err := os.ReadDir(servicesDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		bundle := filepath.Join(servicesDir, e.Name())
		// Generated subtrees: storage (src/mutation, src/query,
		// src/eventbus) + gateway (src/rest, src/mcp transports +
		// schema/ docs). downloads.go / w17events.go live under
		// src/rest now, covered by the src/rest RemoveAll.
		for _, sub := range []string{"deploy", "src/mutation", "src/query", "src/eventbus", "src/rest", "src/mcp", "schema"} {
			_ = os.RemoveAll(filepath.Join(bundle, sub))
		}
		for _, f := range []string{
			"go.mod", "go.sum", "Dockerfile", "compose.yaml",
			".env", ".env.defaults", ".env.example",
			"src/main.go",
		} {
			_ = os.Remove(filepath.Join(bundle, f))
		}
		_ = os.Remove(filepath.Join(bundle, "src")) // drops src/ only if empty
		_ = os.Remove(bundle)                       // drops bundle only if empty
	}
	_ = os.Remove(servicesDir) // drops services dir only if empty
	fmt.Fprintf(core.Stdout, "cleaned %s (preserved hand-written packages)\n", servicesDir)
}

// cacheCap mirrors BuildCmd's: `up --build` and `stack build` must hold one
// project's cache to ONE ceiling, or whichever command ran last would decide it.
func (c *UpCmd) cacheCap() string {
	if v := strings.TrimSpace(c.CacheCap); v != "" {
		return v
	}
	return docker.DefaultCacheCap
}
