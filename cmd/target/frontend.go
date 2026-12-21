package target

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/wandering-compiler/w17ctl/internal/core"
	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
	"github.com/wandering-compiler/sdk/go/tooling/pathguard"
)

// FrontendCmd is `w17ctl target frontend <leaf>`.
type FrontendCmd struct {
	Add FrontendAddCmd `cmd:"" help:"Add a web frontend: its generated client (clients[]), its frontend: block in w17/infra.yaml and a minimal app (Vite react/vue/svelte/vanilla, or Next) — in an existing app only the missing pieces. Nothing that exists is overwritten."`
}

// FrontendAddCmd is `w17ctl target frontend add <name>`
// — a web frontend as a target of the project, its API on its own origin.
//
// The console decides the client entry, the infra block, the workspace and
// its package manager, and the files of the app. This command tells it which
// of a fixed set of paths exist (never a listing of the app) and writes what
// comes back — each file only where nothing is, created exclusively, inside
// the app's directory, so an app that exists is never overwritten and nothing
// outside the app is touched. What the console sends is checked like
// codegen's output: the console is a trust boundary.
type FrontendAddCmd struct {
	Name        string   `arg:"" help:"The frontend's name: the workload in w17/infra.yaml, and its directory unless --dir says otherwise."`
	Framework   string   `name:"framework" required:"" enum:"react,vue,svelte,vanilla,next" help:"react | vue | svelte | vanilla (a Vite bundle the gateway serves) | next (a Next server of its own)."`
	Serve       string   `name:"serve" enum:",static,node" default:"" help:"static | node. Default: node for next, static otherwise."`
	Dir         string   `name:"dir" placeholder:"PATH" help:"The app's directory, project-relative (default: the name)."`
	API         string   `name:"api" placeholder:"SURFACE" help:"The REST surface it talks to (app-api). Default: the one its client implies, resolved at codegen."`
	RestSurface string   `name:"rest-surface" placeholder:"NAME" help:"Scope its generated client to one (w17.rest_api) surface by name. Default: the whole project."`
	Wire        string   `name:"wire" placeholder:"NAME" help:"The client's wire: json | protobuf | unspecified."`
	Host        []string `name:"host" sep:"none" help:"frontend.hosts: a label, a host name or @ (the environment's domain); repeatable. Default: the preset's (an environment's only frontend takes its domain)."`
	SSR         bool     `name:"ssr" help:"Its gateway renders its pages for crawlers and link-preview bots (a static react, vue or svelte app): adds the server entry (src/entry-server), its Vite config and the build:ssr script, and the index.html markers where a rendered page goes."`
	NoLock      bool     `name:"no-lock" help:"Do not bring the lockfile in line with a package.json the scaffold wrote (it runs the package manager, scripts disabled, in the pinned Node image, in docker)."`
	LockPath    string   `name:"lock" placeholder:"PATH" default:"w17/lock.yaml" help:"Path to the lock file (w17/infra.yaml sits beside it)."`
	Console     string   `name:"console" placeholder:"grpcs://HOST:PORT" env:"W17_CONSOLE_ADDR" help:"gRPC endpoint of the console. Optional — falls back to the console you are logged in to, then the binary's compile-time default."`
}

// frontendNodeImage is the image the lockfile is refreshed in: the gateway
// image's frontend stage's, digest-pinned (srcgo genmain.FrontendNodeImage —
// a test holds the two equal). The client owns it: the console names
// neither the image nor the command, only the package manager.
const frontendNodeImage = "node:22.23.5-alpine@sha256:4e5e4d771c83a7427bf92fa7706b43a3bb0e0374ff2583319a4af2e46e05e694"

// managerFiles are the package managers' files the console reads a workspace
// from, probed in the app's directory and every directory above it, with the
// workspace's .dockerignore.
var managerFiles = []string{
	"package.json", "package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml", "pnpm-workspace.yaml",
	"yarn.lock", ".yarnrc.yml", "bun.lock", "bun.lockb", ".dockerignore",
}

// workspaceLockfiles name a directory's package manager, in the order the
// console (and the gateway image's Node stage) tries them. The client reads
// the workspace from its own probe with the same table and holds the
// console's answer to it.
var workspaceLockfiles = []struct{ file, pm string }{
	{"pnpm-lock.yaml", "pnpm"},
	{"yarn.lock", "yarn"},
	{"package-lock.json", "npm"},
	{"npm-shrinkwrap.json", "npm"},
}

// appProbes are the paths, relative to the app's directory, whose existence
// the console is told: what the scaffold may write, and what decides its
// shape (an existing package.json, the router directories app/, pages/,
// src/app/, src/pages/ and src/ that place a Next app's routes, the client's
// directory in use). The console is told nothing else about the app — a
// path the scaffold adds that is missing here is still never overwritten
// (the write is exclusive); a test holds the list to what the scaffold
// renders.
var appProbes = []string{
	"package.json", "index.html", "vite.config.ts", "tsconfig.json", ".gitignore", ".dockerignore", "Dockerfile",
	"next.config.js", "next.config.mjs", "next.config.ts",
	"src", "src/w17-api.ts", "src/main.ts", "src/main.tsx", "src/App.tsx", "src/App.vue", "src/App.svelte", "src/env.d.ts",
	"src/entry-server.ts", "src/entry-server.tsx", "vite.config.ssr.ts",
	"public/.gitkeep", "instrumentation.ts", "src/instrumentation.ts",
	"app", "app/layout.tsx", "app/page.tsx", "app/api/[...path]/route.ts", "app/healthz/route.ts", "pages",
	"src/app", "src/app/layout.tsx", "src/app/page.tsx", "src/app/api/[...path]/route.ts", "src/app/healthz/route.ts", "src/pages",
}

// clientProbe is the generated client's directory under the app: reported
// when it holds anything (a client generated before, or files of the app's
// own, which the console refuses to put a client over).
const clientProbe = "api"

// allowedDotFiles are the only dot-names a scaffold path may carry, and only
// as its file name: no dot-directory at all (.git, .github, .claude,
// .cursor, .vscode, .idea — each runs something on the developer's machine
// or in CI), and no other dot-file (.envrc).
var allowedDotFiles = map[string]bool{".gitignore": true, ".dockerignore": true, ".gitkeep": true}

// ignoreLines are the only lines the client appends to the app's .gitignore:
// the generated client, the dependencies, and the build output (a Vite
// bundle's dist/, Next's .next/ and next-env.d.ts). The client owns the set
// as it owns the lockfile's command — a line outside it is refused, a
// negation (`!.env`) above all, which would un-ignore what the project's
// ignore files keep out of git.
var ignoreLines = map[string]bool{"/api/": true, "node_modules/": true, "/dist/": true, "/.next/": true, "next-env.d.ts": true}

// appSegment is every name the scaffold writes under the app's directory
// ([...path] included): no space, `~` (a Windows short name, GIT~1) or `:`
// (an NTFS stream), nothing a file system folds or ignores.
var appSegment = regexp.MustCompile(`^[A-Za-z0-9._@()\[\]-]+$`)

// shortName is a Windows 8.3 alias (GIT~1 is .git).
var shortName = regexp.MustCompile(`~[0-9]`)

// windowsReserved are the device names Windows resolves in any directory,
// with any extension (con, nul.ts).
var windowsReserved = map[string]bool{"con": true, "prn": true, "aux": true, "nul": true, "conin$": true, "conout$": true, "clock$": true}

func (c *FrontendAddCmd) Run() error {
	const op = "target frontend add"
	root := filepath.Dir(filepath.Dir(c.LockPath))
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	dir := c.Dir
	if dir == "" {
		dir = c.Name
	}
	dir = path.Clean(filepath.ToSlash(dir))
	if err := checkAppDir(root, dir); err != nil {
		return fmt.Errorf("%s: --dir %q: %w", op, dir, err)
	}
	existing, err := probeExisting(root, dir)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	ctx, pm, err := probedWorkspace(dir, existing)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	wire := ""
	if c.Wire != "" {
		if wire, err = parseClientWire(c.Wire); err != nil {
			return fmt.Errorf("%s: %w", op, err)
		}
	}
	var (
		sc           *codegenpb.FrontendScaffold
		wrotePackage bool
		report       []string
	)
	// The app's files first, then the lock and w17/infra.yaml: a file that
	// cannot be written leaves both as they were, and a save that fails
	// takes back the files this run created.
	_, err = core.EditInfraOnDiskStaged(op, c.Console, c.LockPath, func(*codegenpb.LockView) (*codegenpb.LockEditIntent, error) {
		return &codegenpb.LockEditIntent{Intent: &codegenpb.LockEditIntent_AddFrontend{AddFrontend: &codegenpb.AddFrontendIntent{
			Name: c.Name, Framework: c.Framework, Serve: c.Serve, Dir: dir, Api: c.API,
			RestSurface: c.RestSurface, Wire: wire, Existing: existing, Hosts: c.Host, Ssr: c.SSR,
		}}}, nil
	}, func(resp *codegenpb.EditLockResponse) (func(), error) {
		sc = resp.GetFrontend()
		if sc == nil {
			return nil, errors.New("the console returned no scaffold — it predates `target frontend add`")
		}
		if err := checkScaffold(dir, ctx, pm, sc); err != nil {
			return nil, err
		}
		tx, err := writeScaffold(root, dir, sc)
		if err != nil {
			return nil, err
		}
		wrotePackage, report = tx.wrotePackage, tx.report
		return tx.undo, nil
	})
	if err != nil {
		return err
	}
	for _, l := range report {
		fmt.Fprintf(core.Stdout, "%s: %s\n", op, l)
	}
	if sc.GetLockDir() != "" && wrotePackage {
		hint := lockHint(root, sc)
		if c.NoLock {
			fmt.Fprintf(core.Stdout, "%s: --no-lock — run `%s` in %s before the first build (the image installs from the lockfile only)\n", op, hint, sc.GetLockDir())
		} else if err := refreshLockfileFn(root, sc); err != nil {
			fmt.Fprintf(core.Stderr, "%s: the lockfile was not brought in line with package.json (%v) — run `%s` in %s before the first build\n", op, err, hint, sc.GetLockDir())
		} else {
			fmt.Fprintf(core.Stdout, "%s: %s's %s lockfile is in line with package.json — commit it\n", op, sc.GetLockDir(), sc.GetPackageManager())
		}
	}
	fmt.Fprintf(core.Stdout, "%s: %s added (context %s, %s) — next: `w17ctl codegen` (writes its client), then `w17ctl stack up`\n", op, c.Name, sc.GetContext(), sc.GetPackageManager())
	return nil
}

// checkAppDir holds the app's directory to the rules a scaffold path is held
// to — inside the project, not its root, no dot-directory, not w17/ (the
// generated tree, in any case: a case-insensitive file system folds W17/
// onto it), no name a file system folds or ignores — and refuses a symlink
// among the parts of it that exist, before the console is told anything
// about what lies under it.
func checkAppDir(root, dir string) error {
	if dir == "." || dir == ".." || strings.HasPrefix(dir, "../") || path.IsAbs(dir) || strings.Contains(dir, `\`) {
		return errors.New("a directory inside the project, not its root")
	}
	segs := strings.Split(dir, "/")
	if strings.EqualFold(segs[0], "w17") {
		return errors.New("w17/ is the generated tree")
	}
	for i, seg := range segs {
		if strings.HasPrefix(seg, ".") {
			return fmt.Errorf("%q is a dot-directory", seg)
		}
		if err := segmentErr(seg); err != nil {
			return err
		}
		d := strings.Join(segs[:i+1], "/")
		info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(d)))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil // the rest is created by the scaffold
		case err != nil:
			return err
		case info.Mode()&fs.ModeSymlink != 0:
			return fmt.Errorf("%s is a symlink — the app's directory is a directory of the project", d)
		case !info.IsDir():
			return fmt.Errorf("%s is not a directory", d)
		}
	}
	return nil
}

// segmentErr refuses a path segment a file system reads as another name or
// as a device: a control, format (zero-width, bidi) or otherwise ignorable
// code point (HFS+ drops them, so `.g‌it` is .git), a Windows device
// name (con, nul.ts, com1), an 8.3 short name (GIT~1), an NTFS stream
// (`:`), a character Windows refuses, and a trailing dot or space (Windows
// strips them).
func segmentErr(seg string) error {
	for _, r := range seg {
		if r < 0x20 || r == 0x7f || unicode.In(r, unicode.Cc, unicode.Cf, unicode.Co, unicode.Cs, unicode.Zl, unicode.Zp,
			unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point) {
			return fmt.Errorf("%q holds the invisible or control character %U", seg, r)
		}
		if strings.ContainsRune(`:<>"|?*`, r) {
			return fmt.Errorf("%q holds %q, which Windows reads as a stream or refuses", seg, r)
		}
	}
	if shortName.MatchString(seg) {
		return fmt.Errorf("%q looks like a Windows short name (GIT~1 is .git)", seg)
	}
	if strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
		return fmt.Errorf("%q ends in a dot or a space, which Windows strips", seg)
	}
	base := []rune(strings.ToLower(strings.TrimRight(strings.SplitN(seg, ".", 2)[0], " ")))
	if windowsReserved[string(base)] || len(base) == 4 && (string(base[:3]) == "com" || string(base[:3]) == "lpt") &&
		strings.ContainsRune("0123456789¹²³", base[3]) {
		return fmt.Errorf("%q is a Windows device name", seg)
	}
	return nil
}

// probeExisting is what the console is told about the disk: which of
// appProbes exist under dir, whether dir/api holds anything, and which of
// managerFiles exist in dir and each directory above it — each path once.
func probeExisting(root, dir string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	add := func(rel string) {
		if !seen[rel] {
			seen[rel] = true
			out = append(out, rel)
		}
	}
	for _, p := range appProbes {
		rel := path.Join(dir, p)
		if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel))); err == nil {
			add(rel)
		}
	}
	client := path.Join(dir, clientProbe)
	switch entries, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(client))); {
	case err == nil && len(entries) > 0:
		add(client)
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		add(client) // a file, or a directory it cannot read: in use either way
	}
	for d := dir; ; d = path.Dir(d) {
		for _, f := range managerFiles {
			rel := path.Join(d, f)
			if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel))); err == nil {
				add(rel)
			}
		}
		if d == "." {
			break
		}
	}
	return out, nil
}

// probedWorkspace is the build context and package manager the probe
// implies: the nearest directory from dir up holding a lockfile, and its
// manager; with none, dir itself and npm. bun is refused here, before the
// console is asked.
func probedWorkspace(dir string, existing []string) (ctx, pm string, err error) {
	has := map[string]bool{}
	for _, p := range existing {
		has[p] = true
	}
	for d := dir; ; d = path.Dir(d) {
		for _, l := range workspaceLockfiles {
			if has[path.Join(d, l.file)] {
				return d, l.pm, nil
			}
		}
		if has[path.Join(d, "bun.lock")] || has[path.Join(d, "bun.lockb")] {
			return "", "", fmt.Errorf("%s is locked by bun, which a frontend's build does not support — keep a package-lock.json, pnpm-lock.yaml or yarn.lock", d)
		}
		if d == "." {
			return dir, "npm", nil
		}
	}
}

// checkScaffold holds every path the console sent to what the design needs,
// before anything is written: the build context and the package manager the
// ones the client's own probe implies (ctx, pm), the files inside the app's
// directory (and the workspace's .dockerignore, the one file the build
// context needs outside it), the ignore file the app's own and its lines
// the client's closed set, the lockfile's directory the build context.
func checkScaffold(dir, ctx, pm string, sc *codegenpb.FrontendScaffold) error {
	got, err := scaffoldPath(sc.GetContext(), true)
	if err != nil {
		return fmt.Errorf("the console's build context: %w", err)
	}
	if got != ctx {
		return fmt.Errorf("the console's build context %q is not %s, the workspace the nearest lockfile names", sc.GetContext(), ctx)
	}
	if sc.GetPackageManager() != pm {
		return fmt.Errorf("the console's package manager %q is not %s, the one %s's lockfile names", sc.GetPackageManager(), pm, ctx)
	}
	for _, f := range sc.GetFiles() {
		p, err := scaffoldPath(f.GetRelativePath(), false)
		if err != nil {
			return fmt.Errorf("the console's file: %w", err)
		}
		sub, inApp := strings.CutPrefix(p, dir+"/")
		if !inApp {
			if p != path.Join(ctx, ".dockerignore") {
				return fmt.Errorf("the console's file %q is outside %s, the app's directory", f.GetRelativePath(), dir)
			}
			continue
		}
		for _, seg := range strings.Split(sub, "/") {
			if !appSegment.MatchString(seg) {
				return fmt.Errorf("the console's file %q: %q is not a name the scaffold writes", f.GetRelativePath(), seg)
			}
		}
	}
	if g := sc.GetGitignorePath(); g != "" && g != path.Join(dir, ".gitignore") {
		return fmt.Errorf("the console's ignore file %q is not %s", g, path.Join(dir, ".gitignore"))
	}
	for _, l := range sc.GetGitignoreLines() {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "!") {
			return fmt.Errorf("the console's ignore line %q is a negation: it would un-ignore what the project keeps out of git", l)
		}
		if !ignoreLines[t] {
			return fmt.Errorf("the console's ignore line %q is not one the client writes (/api/, node_modules/, /dist/, /.next/, next-env.d.ts)", l)
		}
	}
	if l := sc.GetLockDir(); l != "" && l != ctx {
		return fmt.Errorf("the console's lockfile directory %q is not the build context %s", l, ctx)
	}
	return nil
}

// scaffoldPath is the codegen writer's containment (pathguard: relative, no
// `..`, no control character; never .git) and this command's own rules: no
// dot-directory, no dot-file but allowedDotFiles, nothing under w17/ (in
// any case), no segment segmentErr refuses. A directory (dir) may be the
// project root ".".
func scaffoldPath(rel string, dir bool) (string, error) {
	p := path.Clean(rel)
	if dir && p == "." {
		return p, nil
	}
	if strings.Contains(rel, `\`) {
		return "", fmt.Errorf("%q holds a backslash", rel)
	}
	if _, err := pathguard.Join("/project", rel); err != nil {
		return "", fmt.Errorf("%q: %w", rel, err)
	}
	segs := strings.Split(p, "/")
	if strings.EqualFold(segs[0], "w17") {
		return "", fmt.Errorf("%q is inside w17/, the generated tree", rel)
	}
	for i, seg := range segs {
		if err := segmentErr(seg); err != nil {
			return "", fmt.Errorf("%q: %w", rel, err)
		}
		if !strings.HasPrefix(seg, ".") {
			continue
		}
		if i == len(segs)-1 && !dir && allowedDotFiles[seg] {
			continue
		}
		return "", fmt.Errorf("%q: %s is a dot-name the scaffold never writes", rel, seg)
	}
	return p, nil
}

// created is one path writeScaffold created, under base (a project-relative
// directory the write was rooted at).
type created struct{ base, rel string }

// scaffoldTx is what writeScaffold did, to report it or take it back.
type scaffoldTx struct {
	root         string
	created      []created // files, then directories, in the order created
	ignore       *created  // the ignore file appended to
	ignoreBefore []byte
	wrotePackage bool
	report       []string
}

func (tx *scaffoldTx) record(base string) func(string) {
	return func(rel string) { tx.created = append(tx.created, created{base, rel}) }
}

// undo removes what this run created — never a file it did not create —
// and puts the ignore file back.
func (tx *scaffoldTx) undo() {
	pr, err := os.OpenRoot(tx.root)
	if err != nil {
		return
	}
	defer func() { _ = pr.Close() }()
	at := func(base string) (*os.Root, func()) {
		if base == "." {
			return pr, func() {}
		}
		r, err := pr.OpenRoot(base)
		if err != nil {
			return nil, func() {}
		}
		return r, func() { _ = r.Close() }
	}
	if tx.ignore != nil {
		if r, done := at(tx.ignore.base); r != nil {
			_ = r.WriteFile(tx.ignore.rel, tx.ignoreBefore, 0o644)
			done()
		}
	}
	for i := len(tx.created) - 1; i >= 0; i-- {
		if r, done := at(tx.created[i].base); r != nil {
			_ = r.Remove(tx.created[i].rel)
			done()
		}
	}
}

// writeScaffold writes the scaffold's files — each exclusively, with no
// symlink among its parents and no executable bit — through an os.Root
// opened at the app's directory (and at the build context for the
// workspace's .dockerignore), so a directory swapped for a symlink after it
// was checked is never written through; and appends the ignore file's
// missing lines. On an error it has taken back what it wrote.
func writeScaffold(root, dir string, sc *codegenpb.FrontendScaffold) (*scaffoldTx, error) {
	pr, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer func() { _ = pr.Close() }()
	tx := &scaffoldTx{root: root}
	if err := tx.write(pr, dir, sc); err != nil {
		tx.undo()
		return nil, err
	}
	return tx, nil
}

func (tx *scaffoldTx) write(pr *os.Root, dir string, sc *codegenpb.FrontendScaffold) error {
	app, err := tx.openDir(pr, dir)
	if err != nil {
		return err
	}
	defer func() { _ = app.Close() }()
	for _, f := range sc.GetFiles() {
		rel := path.Clean(f.GetRelativePath())
		base, r := dir, app
		sub, inApp := strings.CutPrefix(rel, dir+"/")
		if !inApp {
			// The workspace's .dockerignore (checkScaffold held it to that).
			base, sub = path.Dir(rel), path.Base(rel)
			if r, err = tx.openDir(pr, base); err != nil {
				return err
			}
			defer func(r *os.Root) { _ = r.Close() }(r)
		}
		wrote, err := writeNew(r, sub, f.GetContents(), tx.record(base))
		if err != nil {
			return err
		}
		if wrote {
			tx.report = append(tx.report, "wrote "+rel)
			if path.Base(rel) == "package.json" {
				tx.wrotePackage = true
			}
		} else {
			tx.report = append(tx.report, "kept "+rel+" (it exists)")
		}
	}
	if g := sc.GetGitignorePath(); g != "" {
		added, before, err := appendMissingLines(app, ".gitignore", sc.GetGitignoreLines(), tx.record(dir))
		if err != nil {
			return err
		}
		if len(added) > 0 {
			if before != nil {
				tx.ignore, tx.ignoreBefore = &created{dir, ".gitignore"}, before
			}
			tx.report = append(tx.report, fmt.Sprintf("%s now ignores %s", g, strings.Join(added, " ")))
		}
	}
	return nil
}

// openDir creates d under pr (no symlink among its parts) and opens an
// os.Root at it — the same directory that was checked, or an error.
func (tx *scaffoldTx) openDir(pr *os.Root, d string) (*os.Root, error) {
	if d == "." {
		return pr.OpenRoot(".")
	}
	if err := mkParents(pr, d+"/_", tx.record(".")); err != nil {
		return nil, err
	}
	checked, err := pr.Lstat(d)
	if err != nil {
		return nil, err
	}
	r, err := pr.OpenRoot(d)
	if err != nil {
		return nil, err
	}
	if opened, err := r.Stat("."); err != nil || !os.SameFile(checked, opened) {
		_ = r.Close()
		return nil, fmt.Errorf("%s changed while the scaffold was written", d)
	}
	return r, nil
}

// mkParents creates rel's parent directories under r, refusing one that is
// a symlink (even to a directory inside the project) or not a directory. It
// records the directories it created.
func mkParents(r *os.Root, rel string, record func(string)) error {
	segs := strings.Split(rel, "/")
	for i := 1; i < len(segs); i++ {
		d := strings.Join(segs[:i], "/")
		info, err := r.Lstat(d)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := r.Mkdir(d, 0o755); err != nil {
				return err
			}
			record(d)
		case err != nil:
			return err
		case info.Mode()&fs.ModeSymlink != 0:
			return fmt.Errorf("%s is a symlink — the scaffold writes through no symlink", d)
		case !info.IsDir():
			return fmt.Errorf("%s is not a directory", d)
		}
	}
	return nil
}

// writeNew creates rel under r with body, only when nothing is there: the
// file is opened exclusively, so not even a file that appeared since the
// probe is overwritten (nor a symlink's target). It reports whether it
// wrote, and records the file and the directories it created.
func writeNew(r *os.Root, rel string, body []byte, record func(string)) (bool, error) {
	if err := mkParents(r, rel, record); err != nil {
		return false, err
	}
	f, err := r.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	record(rel)
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		return false, err
	}
	return true, f.Close()
}

// appendMissingLines adds to the ignore file the lines it lacks (compared
// trimmed, written trimmed, so a rerun adds nothing), keeping what is there.
// It returns the lines added and the file's bytes before (nil when it
// created the file).
func appendMissingLines(r *os.Root, rel string, lines []string, record func(string)) (added []string, before []byte, err error) {
	if err := mkParents(r, rel, record); err != nil {
		return nil, nil, err
	}
	info, err := r.Lstat(rel)
	exists := err == nil
	switch {
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return nil, nil, err
	case exists && !info.Mode().IsRegular():
		return nil, nil, fmt.Errorf("%s is not a regular file", rel)
	}
	var have []byte
	if exists {
		if have, err = r.ReadFile(rel); err != nil {
			return nil, nil, err
		}
	}
	present := map[string]bool{}
	for _, l := range strings.Split(string(have), "\n") {
		present[strings.TrimSpace(l)] = true
	}
	for _, l := range lines {
		if strings.ContainsAny(l, "\r\n") {
			return nil, nil, fmt.Errorf("the console's ignore line %q spans lines", l)
		}
		if t := strings.TrimSpace(l); !present[t] {
			present[t] = true
			added = append(added, t)
		}
	}
	if len(added) == 0 {
		return nil, nil, nil
	}
	var b strings.Builder
	b.Write(have)
	if len(have) > 0 && !strings.HasSuffix(string(have), "\n") {
		b.WriteByte('\n')
	}
	if len(have) > 0 {
		b.WriteString("\n# w17 (target frontend add): the generated client, dependencies and build output.\n")
	}
	for _, l := range added {
		b.WriteString(l + "\n")
	}
	if !exists {
		f, err := r.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return nil, nil, err
		}
		record(rel)
		_, werr := f.WriteString(b.String())
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		return added, nil, werr
	}
	if have == nil {
		have = []byte{}
	}
	return added, have, r.WriteFile(rel, []byte(b.String()), 0o644)
}

// lockCommand is the command that brings a lockfile in line with
// package.json, for the package managers the scaffold supports, with the
// dependencies' install scripts disabled; berry is Yarn 2+ (yarnFlavor).
// The client owns it: the console only names the manager.
func lockCommand(pm string, berry bool) ([]string, error) {
	switch pm {
	case "npm":
		return []string{"npm", "install", "--package-lock-only", "--ignore-scripts", "--no-audit", "--no-fund"}, nil
	case "pnpm":
		return []string{"corepack", "pnpm", "install", "--lockfile-only", "--ignore-scripts"}, nil
	case "yarn":
		if berry {
			// update-lockfile skips the link step, where scripts run;
			// YARN_ENABLE_SCRIPTS=false (below) holds that anyway.
			return []string{"corepack", "yarn", "install", "--mode=update-lockfile"}, nil
		}
		// Yarn 1 has no lockfile-only mode: it runs in a copy of the
		// workspace's manifests (lockRefresh.viaCopy).
		return []string{"corepack", "yarn", "install", "--ignore-scripts", "--non-interactive"}, nil
	}
	return nil, fmt.Errorf("package manager %q: npm, pnpm or yarn", pm)
}

// yarnFlavor reads which Yarn a workspace (its directory on the host)
// runs: berry (2+) when package.json's packageManager names yarn@2 or
// later, or — without a packageManager naming Yarn — when .yarnrc.yml is
// there or yarn.lock is a berry lockfile (`__metadata:`). runnable is
// whether corepack would run that Yarn: a berry lockfile with neither a
// packageManager nor a .yarnrc.yml (its yarnPath) gets Yarn 1 from it.
func yarnFlavor(host string) (berry, runnable bool) {
	var pkg struct {
		PackageManager string `json:"packageManager"`
	}
	if b, err := readRegular(filepath.Join(host, "package.json"), 4<<20); err == nil {
		_ = json.Unmarshal(b, &pkg)
	}
	if v, ok := strings.CutPrefix(strings.TrimSpace(pkg.PackageManager), "yarn@"); ok {
		major, _, _ := strings.Cut(v, ".")
		n, err := strconv.Atoi(major)
		return err == nil && n >= 2, true
	}
	if _, err := readRegular(filepath.Join(host, ".yarnrc.yml"), 1<<20); err == nil {
		return true, true
	}
	if b, err := readRegular(filepath.Join(host, "yarn.lock"), 64<<10); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if strings.TrimRight(l, "\r") == "__metadata:" {
				return true, false
			}
		}
	}
	return false, true
}

// readRegular reads at most limit bytes of a regular file (never through a
// symlink).
func readRegular(p string, limit int64) ([]byte, error) {
	info, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", p)
	}
	f, err := os.Open(p) // #nosec G304 -- a package manager's file in the checked lockfile directory
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, limit))
}

// lockHint is the command the developer is told to run themselves: the one
// the client would run, berry or not.
func lockHint(root string, sc *codegenpb.FrontendScaffold) string {
	berry := false
	if sc.GetPackageManager() == "yarn" {
		if lockDir, err := scaffoldPath(sc.GetLockDir(), true); err == nil {
			berry, _ = yarnFlavor(filepath.Join(root, filepath.FromSlash(lockDir)))
		}
	}
	argv, err := lockCommand(sc.GetPackageManager(), berry)
	if err != nil {
		return "the package manager's install"
	}
	return strings.Join(argv, " ")
}

// lockRefresh is how the lockfile is brought in line: argv in the pinned
// image, in dir (the lockfile's directory on the host) — or, for Yarn 1,
// which writes node_modules beside the lockfile whatever it is asked, in a
// copy of the workspace's manifests, of which only yarn.lock comes back.
type lockRefresh struct {
	dir     string
	argv    []string
	viaCopy bool
}

// planLockRefresh is the refresh for the scaffold: its lockfile's
// directory — which checkScaffold held to the build context the client's
// probe found, inside the project — with no symlink on the way to it.
func planLockRefresh(root string, sc *codegenpb.FrontendScaffold) (lockRefresh, error) {
	lockDir, err := scaffoldPath(sc.GetLockDir(), true)
	if err != nil {
		return lockRefresh{}, err
	}
	if lockDir != "." {
		segs := strings.Split(lockDir, "/")
		for i := 1; i <= len(segs); i++ {
			d := strings.Join(segs[:i], "/")
			info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(d)))
			if err != nil {
				return lockRefresh{}, err
			}
			if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
				return lockRefresh{}, fmt.Errorf("%s is not a directory (a symlink is not followed)", d)
			}
		}
	}
	host := root
	if lockDir != "." {
		host = filepath.Join(root, filepath.FromSlash(lockDir))
	}
	if err := pathguard.Contains(root, host); err != nil {
		return lockRefresh{}, err
	}
	berry, runnable := false, true
	if sc.GetPackageManager() == "yarn" {
		berry, runnable = yarnFlavor(host)
	}
	if !runnable {
		return lockRefresh{}, fmt.Errorf("%s/yarn.lock is a Yarn 2+ lockfile, but neither package.json's packageManager nor a .yarnrc.yml names the Yarn to run — corepack would run Yarn 1; set packageManager", lockDir)
	}
	argv, err := lockCommand(sc.GetPackageManager(), berry)
	if err != nil {
		return lockRefresh{}, err
	}
	return lockRefresh{dir: host, argv: argv, viaCopy: sc.GetPackageManager() == "yarn" && !berry}, nil
}

// dockerArgs is the `docker run` of the refresh with mount at /src: the
// pinned image, the fixed command, as the developer, every capability
// dropped, install scripts disabled.
func (p lockRefresh) dockerArgs(mount string) []string {
	args := []string{"run", "--rm", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"-e", "HOME=/tmp", "-e", "COREPACK_ENABLE_DOWNLOAD_PROMPT=0", "-e", "COREPACK_HOME=/tmp/corepack",
		"-e", "npm_config_ignore_scripts=true", "-e", "YARN_ENABLE_SCRIPTS=false",
		"-v", mount + ":/src", "-w", "/src"}
	if uid, gid := os.Getuid(), os.Getgid(); uid >= 0 && gid >= 0 {
		args = append(args, "--user", strconv.Itoa(uid)+":"+strconv.Itoa(gid))
	}
	return append(append(args, frontendNodeImage), p.argv...)
}

// run runs the refresh through docker (dockerRun).
func (p lockRefresh) run(dockerRun func([]string) error) error {
	if !p.viaCopy {
		return dockerRun(p.dockerArgs(p.dir))
	}
	tmp, err := os.MkdirTemp("", "w17ctl-yarn-lock-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := copyForClassicYarn(p.dir, tmp); err != nil {
		return err
	}
	if err := dockerRun(p.dockerArgs(tmp)); err != nil {
		return err
	}
	return copyYarnLockBack(tmp, p.dir)
}

// copyForClassicYarn copies into dst what Yarn 1 resolves a workspace from:
// every package.json under src (node_modules, dot-directories, symlinks and
// the top-level w17/ skipped), and the top-level yarn.lock, .yarnrc and
// .npmrc.
func copyForClassicYarn(src, dst string) error {
	top := map[string]bool{"yarn.lock": true, ".yarnrc": true, ".npmrc": true}
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel != "." && (d.Name() == "node_modules" || strings.HasPrefix(d.Name(), ".") || rel == "w17") {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || (d.Name() != "package.json" && !(top[rel])) {
			return nil
		}
		b, err := os.ReadFile(p) // #nosec G304 -- a manifest under the checked lockfile directory
		if err != nil {
			return err
		}
		out := filepath.Join(dst, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(out), 0o700); err != nil {
			return err
		}
		return os.WriteFile(out, b, 0o600)
	})
}

// copyYarnLockBack brings the copy's yarn.lock into the lockfile's
// directory — the one file of the run that reaches the project, written
// through an os.Root, never through a symlink.
func copyYarnLockBack(tmp, dir string) error {
	b, err := readRegular(filepath.Join(tmp, "yarn.lock"), 256<<20)
	if err != nil {
		return fmt.Errorf("yarn wrote no yarn.lock: %w", err)
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	if info, err := r.Lstat("yarn.lock"); err == nil && !info.Mode().IsRegular() {
		return errors.New("yarn.lock is not a regular file")
	}
	return r.WriteFile("yarn.lock", b, 0o644)
}

// refreshLockfileFn runs the lockfile's refresh in docker; the tests
// replace it.
var refreshLockfileFn = func(root string, sc *codegenpb.FrontendScaffold) error {
	p, err := planLockRefresh(root, sc)
	if err != nil {
		return err
	}
	return p.run(func(args []string) error {
		cmd := exec.Command("docker", args...) // #nosec G204 -- the client's own image and command; the mount is checked above
		cmd.Stdout, cmd.Stderr = core.Stdout, core.Stderr
		return cmd.Run()
	})
}
