package stack

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	project "github.com/wandering-compiler/w17ctl/cmd/project"
	"github.com/wandering-compiler/w17ctl/internal/core"
	"github.com/wandering-compiler/w17ctl/internal/docker"
)

// The project's frontends on the local stack.
//
// Codegen writes w17/compose.frontend.yaml, and docker.FileArgs layers it over
// the project's compose. Everything w17ctl needs to run the frontends is in
// that file's labels — it knows nothing about a frontend beyond them:
//
//   - a service labelled `w17.frontend.role: build` is a static frontend's
//     one-shot build. w17ctl runs it (`docker compose run --rm`) before the
//     stack starts and, while it watches, again a moment after a file changes
//     under the paths of its `w17.frontend.watch` label (directories named in
//     `w17.frontend.ignore` aside). It exits when it is done, so no
//     JavaScript process stays running between builds;
//   - a service labelled `w17.frontend.role: dev` is a frontend's dev server,
//     which only `stack up --dev <name>` starts (its compose profile is
//     `w17-dev-<name>`); a node frontend's own service is scaled to zero
//     beside it;
//   - `w17.frontend.dirs` are the directories a service mounts, which w17ctl
//     creates as the developer before compose runs (compose would create a
//     missing one as root);
//   - `w17.frontend.restart` on a one-shot build names the services w17ctl
//     restarts once it built: the gateway of a frontend rendered for bots,
//     which reads the server bundle the build wrote at its start.

// frontendService is one service of the frontends' compose, by its labels.
type frontendService struct {
	Service string
	Name    string
	Role    string
	Watch   []string
	Ignore  []string
	Dirs    []string
	Restart []string
}

const (
	frontendRoleBuild = "build"
	frontendRoleServe = "serve"
	frontendRoleDev   = "dev"
)

// frontendServices reads the frontends' compose; none when the project has
// no frontend (no file).
func frontendServices(root string) ([]frontendService, error) {
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(docker.FrontendComposeFile)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var doc struct {
		Services map[string]struct {
			Labels map[string]string `yaml:"labels"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", docker.FrontendComposeFile, err)
	}
	var out []frontendService
	for svc, s := range doc.Services {
		name := s.Labels["w17.frontend"]
		if name == "" {
			continue
		}
		out = append(out, frontendService{
			Service: svc, Name: name, Role: s.Labels["w17.frontend.role"],
			Watch: splitList(s.Labels["w17.frontend.watch"]), Ignore: splitList(s.Labels["w17.frontend.ignore"]),
			Dirs: splitList(s.Labels["w17.frontend.dirs"]), Restart: splitList(s.Labels["w17.frontend.restart"]),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Service < out[j].Service })
	return out, nil
}

func splitList(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func servicesWithRole(svcs []frontendService, role string) []frontendService {
	var out []frontendService
	for _, s := range svcs {
		if s.Role == role {
			out = append(out, s)
		}
	}
	return out
}

// ensureFrontendDirs creates every directory a frontend service mounts, as
// the developer.
func ensureFrontendDirs(root string, svcs []frontendService) error {
	for _, s := range svcs {
		for _, d := range s.Dirs {
			abs, err := projectPath(root, d)
			if err != nil {
				return fmt.Errorf("frontend %s: %w", s.Name, err)
			}
			if err := os.MkdirAll(abs, 0o755); err != nil {
				return fmt.Errorf("frontend %s: %w", s.Name, err)
			}
		}
	}
	return nil
}

// projectPath joins a project-relative path of the generated file onto root,
// refusing one that leaves it.
func projectPath(root, rel string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(rel))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s names %q, which is not inside the project", docker.FrontendComposeFile, rel)
	}
	return filepath.Join(root, clean), nil
}

// frontendUserEnv runs the one-shot builds and dev servers as the developer,
// so what they write into the tree (node_modules, dist) is theirs.
func frontendUserEnv() []string {
	uid, gid := os.Getuid(), os.Getgid()
	if uid < 0 || gid < 0 {
		return nil // no numeric ids here (Windows): the image's own user
	}
	return []string{"W17_UID=" + strconv.Itoa(uid), "W17_GID=" + strconv.Itoa(gid)}
}

// runFrontendBuildFn runs one one-shot build; the tests replace it.
var runFrontendBuildFn = func(root string, env, files []string, b frontendService) error {
	return docker.RunComposeEnvFn(root, append(append([]string{}, env...), frontendUserEnv()...),
		append(append([]string{}, files...), "run", "--rm", "--no-deps", b.Service)...)
}

// buildFrontends runs every one-shot build once. A failed build does not stop
// the stack: the gateway keeps serving what the last good build left, and the
// next change is built again. It returns the frontends that failed.
func buildFrontends(root string, env, files []string, builds []frontendService) []string {
	var failed []string
	for _, b := range builds {
		start := time.Now()
		fmt.Fprintf(core.Stdout, "frontend %s: building (%s)\n", b.Name, b.Service)
		if err := runFrontendBuildFn(root, env, files, b); err != nil {
			fmt.Fprintf(core.Stderr, "frontend %s: the build failed (%v) — the gateway serves what the last good build left; fix it and save, or run `w17ctl stack watch`\n", b.Name, err)
			failed = append(failed, b.Name)
			continue
		}
		fmt.Fprintf(core.Stdout, "frontend %s: built in %s\n", b.Name, time.Since(start).Round(100*time.Millisecond))
	}
	return failed
}

// --- the watcher ----------------------------------------------------------

// The watcher polls: a walk of each frontend's sources every interval,
// comparing every file's size and modification time. It needs no OS watch
// handle per directory and no dependency, and a walk of an app's sources
// (node_modules and dist skipped) costs milliseconds.
var (
	watchInterval = 500 * time.Millisecond
	// watchQuiet is how long the sources must stay unchanged after a change
	// before the build runs, so a save of several files is one build.
	watchQuiet = 400 * time.Millisecond
)

type fileStamp struct {
	size int64
	mod  time.Time
}

// snapshot is every file under the roots, ignored directories aside.
func snapshot(root string, b frontendService) map[string]fileStamp {
	out := map[string]fileStamp{}
	for _, rel := range b.Watch {
		top, err := projectPath(root, rel)
		if err != nil {
			continue
		}
		_ = filepath.WalkDir(top, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil // vanished mid-walk, or unreadable: not a change worth a build
			}
			if d.IsDir() {
				if p != top && ignoredDir(d.Name(), b.Ignore) {
					return filepath.SkipDir
				}
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			out[p] = fileStamp{size: info.Size(), mod: info.ModTime()}
			return nil
		})
	}
	return out
}

// ignoredDir reports a directory the watcher skips: one named in ignore, or
// any dot-directory when ignore holds ".*". Files are never ignored by name
// (a change to .env is a change to the build).
func ignoredDir(name string, ignore []string) bool {
	for _, pat := range ignore {
		if pat == name || (pat == ".*" && strings.HasPrefix(name, ".")) {
			return true
		}
	}
	return false
}

func sameSnapshot(a, b map[string]fileStamp) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// watchFrontends rebuilds each frontend a quiet moment after its sources
// change, until ctx ends. A change made while a build runs is built next.
func watchFrontends(ctx context.Context, root string, env, files []string, builds []frontendService) error {
	if len(builds) == 0 {
		return nil
	}
	last := make([]map[string]fileStamp, len(builds))
	for i, b := range builds {
		last[i] = snapshot(root, b)
	}
	var names []string
	for _, b := range builds {
		names = append(names, b.Name+" ("+strings.Join(b.Watch, ", ")+")")
	}
	fmt.Fprintf(core.Stdout, "watching %s — a change is built a moment after it is saved; Ctrl-C stops watching (the stack keeps running)\n", strings.Join(names, ", "))
	tick := time.NewTicker(watchInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		for i, b := range builds {
			cur := snapshot(root, b)
			if sameSnapshot(cur, last[i]) {
				continue
			}
			// Wait until the sources hold still.
			for {
				select {
				case <-ctx.Done():
					return nil
				case <-time.After(watchQuiet):
				}
				next := snapshot(root, b)
				if sameSnapshot(next, cur) {
					break
				}
				cur = next
			}
			last[i] = cur
			built := []frontendService{b}
			restartBuilt(root, env, files, built, buildFrontends(root, env, files, built))
		}
	}
}

// watchUntilInterrupted runs watchFrontends until Ctrl-C (or SIGTERM).
var watchUntilInterrupted = func(root string, env, files []string, builds []frontendService) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := watchFrontends(ctx, root, env, files, builds)
	fmt.Fprintln(core.Stdout, "stopped watching — the stack is still running (`w17ctl stack watch` watches again)")
	return err
}

// devSelection resolves `stack up --dev <name>…` against the frontends' dev
// servers: the compose profiles to turn on, the node frontends' own services
// to scale to zero beside their dev servers, and the static frontends whose
// build the dev server replaces.
func devSelection(svcs []frontendService, names []string) (profiles, scaleZero []string, replaced map[string]bool, err error) {
	replaced = map[string]bool{}
	var known []string
	devOf := map[string]bool{}
	serves := map[string]bool{}
	for _, s := range svcs {
		switch s.Role {
		case frontendRoleDev:
			devOf[s.Name] = true
			known = append(known, s.Name)
		case frontendRoleServe:
			serves[s.Name] = true
		}
	}
	sort.Strings(known)
	for _, n := range names {
		if !devOf[n] {
			if len(known) == 0 {
				return nil, nil, nil, fmt.Errorf("stack up --dev %s: the project runs no frontend with a dev server (w17/infra.yaml frontend:, then w17ctl codegen)", n)
			}
			return nil, nil, nil, fmt.Errorf("stack up --dev %s: no such frontend — the frontends with a dev server: %s", n, strings.Join(known, ", "))
		}
		profiles = append(profiles, "--profile", "w17-dev-"+n)
		if serves[n] {
			scaleZero = append(scaleZero, "--scale", n+"=0")
		}
		replaced[n] = true
	}
	return profiles, scaleZero, replaced, nil
}

// devServiceNames are the compose services of the dev servers devRuns asks
// for.
func devServiceNames(svcs []frontendService, devRuns map[string]bool) []string {
	var out []string
	for _, s := range servicesWithRole(svcs, frontendRoleDev) {
		if devRuns[s.Name] {
			out = append(out, s.Service)
		}
	}
	return out
}

// WatchCmd — `w17ctl stack watch`: rebuild the static frontends on change,
// against a stack that is already up.
type WatchCmd struct{}

func (c *WatchCmd) Run() error {
	root, err := core.FindProjectRoot()
	if err != nil {
		return err
	}
	svcs, err := frontendServices(root)
	if err != nil {
		return err
	}
	builds := servicesWithRole(svcs, frontendRoleBuild)
	if len(builds) == 0 {
		return fmt.Errorf("stack watch: the project has no static frontend to build (w17/infra.yaml `frontend: {serve: static}`, then w17ctl codegen)")
	}
	if err := ensureFrontendDirs(root, svcs); err != nil {
		return err
	}
	env, err := frontendComposeEnv(root)
	if err != nil {
		return err
	}
	files := docker.FileArgs(root)
	restartBuilt(root, env, files, builds, buildFrontends(root, env, files, builds))
	return watchUntilInterrupted(root, env, files, builds)
}

// frontendComposeEnv is the environment `stack up` gives compose (the
// project's assigned host ports), for a compose call outside `stack up`.
func frontendComposeEnv(root string) ([]string, error) {
	cfg, err := core.LoadDevConfigFn()
	if err != nil {
		return nil, err
	}
	name, err := project.EnsureRegistered(cfg, root)
	if err != nil {
		return nil, err
	}
	return project.BuildUpEnv(cfg.Projects[name], nil), nil
}

// restartAfterBuildFn restarts services of the stack (`docker compose
// restart`); the tests replace it.
var restartAfterBuildFn = func(root string, env, files []string, svcs []string) error {
	return docker.RunComposeEnvFn(root, env, append(append(append([]string{}, files...), "restart"), svcs...)...)
}

// restartBuilt restarts the services each built frontend names
// (`w17.frontend.restart`: the gateway of a frontend rendered for bots,
// which reads the server bundle at its start), for every build that did not
// fail. A restart that fails is said, and the stack goes on.
func restartBuilt(root string, env, files []string, builds []frontendService, failed []string) {
	skip := map[string]bool{}
	for _, f := range failed {
		skip[f] = true
	}
	for _, b := range builds {
		if len(b.Restart) == 0 || skip[b.Name] {
			continue
		}
		fmt.Fprintf(core.Stdout, "frontend %s: restarting %s, which renders its pages for bots with the server bundle just built\n", b.Name, strings.Join(b.Restart, ", "))
		if err := restartAfterBuildFn(root, env, files, b.Restart); err != nil {
			fmt.Fprintf(core.Stderr, "frontend %s: restarting %s failed (%v) — bots get pages of the previous build until it restarts\n", b.Name, strings.Join(b.Restart, ", "), err)
		}
	}
}
