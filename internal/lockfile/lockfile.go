// Package lockfile is the thin client's OFFLINE lock reader: a minimal,
// w17ctl-owned view of the routing fields the deploy path needs to read from
// w17/lock.yaml WITHOUT a console round-trip. Apply and rollback are
// deliberately offline — they never contact the console; FETCH is the single
// ONLINE step, and it is the caller that opens this file first. It reads only the
// raw stored fields (connection names + their pinned migration targets +
// project_id); it does NOT resolve Effective* defaults (those are a console
// concern via DescribeLock) and does NOT verify the signature (verification is
// a console concern — the client does zero crypto). The lock is treated as
// local config data the client may read, never as the console's lock types.
package lockfile

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// DefaultPath is the project-root-relative location of the lock file.
const DefaultPath = "w17/lock.yaml"

// WriteAtomic writes data to path crash-safely: it writes to a temp file in
// the SAME directory (so the final os.Rename is a same-filesystem atomic
// swap, never a cross-device copy) and renames it into place. A crash
// mid-write leaves the old lock intact rather than a truncated signed lock —
// the truncate-in-place os.WriteFile alternative can corrupt the lock on a
// partial write. The lock is not secret, so perm is typically 0o644.
func WriteAtomic(path string, data []byte, perm fs.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("lockfile: temp for %s: %w", path, err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("lockfile: write %s: %w", path, err)
	}
	// Durable before it becomes the lock: without the fsync a power loss after
	// the rename can leave the NAME pointing at a file whose data never reached
	// the disk — an empty lock where a whole one was.
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("lockfile: sync %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("lockfile: close %s: %w", path, err)
	}
	if err := os.Chmod(tmpPath, perm); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("lockfile: chmod %s: %w", path, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("lockfile: rename %s: %w", path, err)
	}
	// The rename is durable once the directory is; best effort, since not
	// every filesystem lets a directory be opened for it.
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	sweepStaleTemps(dir, filepath.Base(path))
	return nil
}

// staleTempAge is how old a leftover temp must be before a later write
// removes it. A live writer holds its temp for milliseconds; an hour-old one
// belongs to a writer that was killed between creating it and renaming it.
const staleTempAge = time.Hour

// sweepStaleTemps removes the temps writers of `base` left behind when they
// were killed mid-write — every crash used to add one, and nothing ever took
// them away. A temp younger than [staleTempAge] may be another writer's in
// flight, and is left alone.
func sweepStaleTemps(dir, base string) {
	matches, err := filepath.Glob(filepath.Join(dir, "."+base+".tmp-*"))
	if err != nil {
		return
	}
	for _, m := range matches {
		if fi, err := os.Lstat(m); err == nil && fi.Mode().IsRegular() && time.Since(fi.ModTime()) > staleTempAge {
			_ = os.Remove(m)
		}
	}
}

// Lock is the subset of w17/lock.yaml the offline deploy path reads. Unknown
// fields (generated_code, secrets, signature, …) are ignored by the YAML
// decoder — this struct is intentionally partial.
//
// Partial on purpose, and so it does NOT refuse a field it does not know (the
// 0.3 contract's "written by a newer w17" rule): it reads routing fields and
// acts on nothing else, and every signed or generating step goes through the
// console, whose lock.Decode refuses a lock it does not fully understand. Both
// formats' spellings of what it reads are read (proto_dir in `sources` or in
// `generated_code`).
type Lock struct {
	// Project is the human project name (the proto package prefix source);
	// ProjectID is the registry key. Both are raw stored strings.
	Project   string `yaml:"project"`
	ProjectID string `yaml:"project_id"`
	// OrgID is the organization this project belongs to, stamped by the
	// console when it signs the lock. Empty on a lock written before the
	// field existed, or one the console has not re-signed since.
	OrgID string `yaml:"org_id"`
	// OrgSlug is the same organization's slug, stamped beside OrgID for a
	// reader of the diff. Never authoritative: OrgID decides. w17ctl uses it
	// only to ASK the console which organizations the caller belongs to when
	// the caller's grants are all org-scoped (see core.orgSlugForRequest),
	// and the answer is then matched by OrgID.
	OrgSlug string `yaml:"org_slug"`
	// W17URL is the console the lock belongs to — whose organization OrgID
	// is. The client never DIALS it (core.ResolveConsoleAddr); it only checks
	// that the console being dialed is that one before sending OrgID's org.
	W17URL      string       `yaml:"w17_url"`
	Connections []Connection `yaml:"connections"`
	// Plugins is the installed-plugin set (the offline read the plugin
	// list/install/update commands use to cross-reference + dedup; the WRITE
	// rides the EditLock plugin intents).
	Plugins []Plugin `yaml:"plugins"`
	// SdkVersion is the sdk/go version the console pinned for this project
	// (`w17ctl sdk pin`); empty when the project does not pin one.
	SdkVersion string `yaml:"sdk_version"`
	// GeneratedCode carries the paths the project chose at init. Read
	// offline so a command can derive what the operator would otherwise
	// have to retype — `migrate generate` used to demand every --proto by
	// hand while the answer sat here.
	GeneratedCode GeneratedCode `yaml:"generated_code"`
	// Sources is where a lock in the 0.3 format (codegen v0.3+) keeps
	// proto_dir; a v0.1/v0.2 lock keeps it in generated_code. Load folds it
	// into GeneratedCode.ProtoDir, so a reader asks one field either way.
	Sources Sources `yaml:"sources"`
}

// Sources mirrors the lock's `sources` block (the console's lock format).
type Sources struct {
	ProtoDir string `yaml:"proto_dir"`
}

// GeneratedCode mirrors the lock's generated_code block (the fields read
// offline; the console owns the rest).
type GeneratedCode struct {
	ProtoDir string `yaml:"proto_dir"`
	// Stubs is the Go stub tree root (`srcgo/gen` conventionally). Its FIRST
	// SEGMENT is the directory holding the project's hand-written Go module,
	// which is where `init` scaffolds the go.mod — so it is how a client finds
	// that module without assuming the convention.
	//
	// Read from disk rather than from DescribeLock on purpose: the projection
	// deliberately does NOT carry a gen dir (field 18 of LockView is reserved
	// for a version of exactly that, added and withdrawn), because the console
	// applies the project's real value server-side. That is right for what the
	// SERVER composes; it leaves the client needing a local answer for a local
	// question — which file on this disk holds the module — and the lock is
	// already here.
	Stubs string `yaml:"stubs"`

	// The other roots codegen writes into. Read for ONE question the client
	// alone can answer: will this project's git commit a generated tree?
	//
	// A `.gitignore` reaches only its own directory and below, so the one
	// codegen writes into `w17/` cannot cover a root outside it — there is no
	// file for the console to fix, and the console never sees the consumer's
	// repo anyway. A consumer put a React client at
	// `frontend/apps/web/api` and committed 91 generated files without being
	// told; the warning that now says so needs these roots.
	//
	// ⚠️ An EMPTY `output_root` is not a root outside `w17/` — it means the
	// default, which codegen derives under the stubs root. Treat it as absent
	// rather than as the project directory.
	PbStubs     []GeneratedRoot `yaml:"pb_stubs"`
	Clients     []GeneratedRoot `yaml:"clients"`
	GrpcClients []GeneratedRoot `yaml:"grpc_clients"`
}

// GeneratedRoot is one `generated_code` entry's output location. Only the root
// and the language are read here — the language because an empty Go root is
// derived under the stubs root; the wire format is the console's business.
type GeneratedRoot struct {
	OutputRoot string `yaml:"output_root"`
	Language   string `yaml:"language"`
}

// OutputRoots returns every generated root beside `w17/`: the set a project's
// own `.gitignore` has to cover.
//
// ⚠️ A root that IS, or contains, the hand-written module root is not a
// generated root. The stubs root is usually `<gen-dir>/gen`, wholly generated,
// but a project may set it to the module root itself (e.g. `stubs: w17src`,
// where its go.mod and every hand-written handler live). Reporting it told the
// author to ignore all their own code. Such a root is replaced by what codegen
// actually writes inside it: the Go pb and grpc-client trees, derived the way
// the console derives them (`<stubs>/pb`, `<stubs>/clients`) when an entry
// leaves its root empty.
func (g GeneratedCode) OutputRoots() []string {
	modRoot := g.GenDir()
	holdsHandWritten := func(r string) bool {
		return modRoot != "" && (r == modRoot || strings.HasPrefix(modRoot, r+"/"))
	}
	var out []string
	add := func(r string) {
		if r = strings.Trim(strings.TrimSpace(r), "/"); r != "" && !holdsHandWritten(r) {
			out = append(out, r)
		}
	}
	stubs := strings.Trim(strings.TrimSpace(g.Stubs), "/")
	// Derive the empty Go roots only when the stubs root itself was dropped;
	// otherwise it already covers them and naming both says the same twice.
	derive := stubs != "" && holdsHandWritten(stubs)
	add(stubs)
	goRoot := func(e GeneratedRoot, sub string) string {
		if e.OutputRoot == "" && derive && strings.EqualFold(e.Language, "go") {
			return stubs + "/" + sub
		}
		return e.OutputRoot
	}
	for _, e := range g.PbStubs {
		add(goRoot(e, "pb"))
	}
	for _, e := range g.Clients {
		add(e.OutputRoot)
	}
	for _, e := range g.GrpcClients {
		add(goRoot(e, "clients"))
	}
	return out
}

// GenDir is the directory holding the project's hand-written Go module: the
// first segment of the stubs root. Empty when the lock does not say, and the
// caller then keeps the convention.
func (g GeneratedCode) GenDir() string {
	s := strings.Trim(g.Stubs, "/")
	if s == "" {
		return ""
	}
	if i := strings.Index(s, "/"); i > 0 {
		return s[:i]
	}
	return s
}

// Plugin mirrors a lock plugins[] entry's identity fields.
type Plugin struct {
	Name    string `yaml:"name"`
	Version string `yaml:"version"`
	Source  string `yaml:"source"`

	// Git carries a git-sourced plugin's provenance. Nil for `internal`
	// plugins and for locks written before the field existed — absent means
	// "this lock predates the question", not "no provenance required", so a
	// reader skips the check rather than failing it.
	Git *GitPin `yaml:"git"`
}

// GitPin mirrors the lock's git coordinates for one plugin. The client reads
// them to know what to re-fetch and what the tree on disk is supposed to be;
// it does not decide anything with them — the console owns that.
type GitPin struct {
	Repo   string `yaml:"repo"`
	Ref    string `yaml:"ref"`
	Commit string `yaml:"commit"`
	Digest string `yaml:"digest"`
}

// Connection mirrors the lock's connection entry's routing fields. Dialect /
// version live in proto, not the lock; the lock tracks the pinned deploy target.
type Connection struct {
	Name                string `yaml:"name"`
	TargetMigrationID   string `yaml:"target_migration_id"`
	TargetContentSha256 string `yaml:"target_content_sha256"`
}

// Load reads + YAML-decodes the lock at path into the partial Lock view. It
// does not verify the signature (the client does no crypto) — it only reads the
// routing fields. A missing / unreadable / malformed file is an error the
// caller surfaces.
func Load(path string) (*Lock, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("lockfile: read %s: %w", path, err)
	}
	var lk Lock
	if err := yaml.Unmarshal(data, &lk); err != nil {
		return nil, fmt.Errorf("lockfile: parse %s: %w", path, err)
	}
	if lk.Sources.ProtoDir != "" {
		lk.GeneratedCode.ProtoDir = lk.Sources.ProtoDir
	}
	return &lk, nil
}
