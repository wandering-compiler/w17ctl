package migrate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc/status"

	"github.com/wandering-compiler/w17ctl/internal/core"
	"github.com/wandering-compiler/w17ctl/internal/lockfile"
	"github.com/wandering-compiler/w17ctl/internal/migdecisions"
	"github.com/wandering-compiler/w17ctl/internal/schema"
	"github.com/wandering-compiler/w17ctl/internal/storageclient"
	w17registrypb "github.com/wandering-compiler/sdk/go/pb/w17registry"
)

// ====================================================================
// `w17ctl migrate check` — what would `migrate generate` do now?
// ====================================================================
//
// A pull request's gate for schema changes. It asks the console to plan a
// push of the current proto WITHOUT storing anything (PushSchema dry_run),
// with the decisions in w17/migrate-decisions/, and says whether a release
// could generate its migrations unattended.
//
// It never mints: no migration, no revision, no lock pin — which is also why
// a project whose migrations only CI may write (ci_only) still lets every
// member run it.
//
// # Exit codes — distinct, because a pipeline branches on them
//
//	0  nothing to decide: no change, or every change decided
//	2  a change needs a decision — `--write` creates the file to decide in
//	3  a decision file needs tidying (stale, duplicated, conflicting, or not
//	   chosen yet) — `--write` fixes what it can, `--rewrite` starts over
//	4  (--generated only) the proto has changes no stored migration covers,
//	   or the lock does not pin them — run `migrate generate` and commit
//
// The worst condition wins, in the order 3, 2, 4: tidy the files first,
// then decide, then generate.
//
// # Never a dead end
//
// Every non-zero exit names the command that gets out of it. `--write`
// repairs without losing a choice anybody made; `--rewrite` throws every
// decision file away and writes fresh ones from what the console sees now.
// Both only touch w17/migrate-decisions/, and git keeps what they removed.

const (
	exitNeedsDecision = 2
	exitTidyDecisions = 3
	exitNotGenerated  = 4
)

// checkExitError carries a check's exit code through kong (kong.ExitCoder).
type checkExitError struct {
	code int
	msg  string
}

func (e checkExitError) Error() string { return e.msg }
func (e checkExitError) ExitCode() int { return e.code }

// CheckCmd implements `w17ctl migrate check`.
type CheckCmd struct {
	Write     bool     `name:"write" help:"Tidy w17/migrate-decisions/: write a file for every change still needing a decision, delete files nothing needs any more, merge duplicates that agree. Keeps every choice already made."`
	Rewrite   bool     `name:"rewrite" help:"Start the decision files over: delete everything in w17/migrate-decisions/ and write a fresh file for every change needing a decision. Choices made so far must be made again (git still has them). The way out of any mess."`
	Generated bool     `name:"generated" help:"Release gate: also fail (exit 4) when the proto has changes no stored migration covers, or the lock does not pin them — i.e. 'migrate generate' has not run, or its lock was not committed."`
	Protos    []string `name:"proto" short:"p" placeholder:"PROTO" help:"Path to a .proto schema. Repeatable. Empty = every .proto under the project's proto root."`
	ProjectID string   `name:"project" placeholder:"ID" env:"W17_PROJECT_ID" help:"Project identifier. Empty = project_id from w17/lock.yaml."`
	Console   string   `name:"console" placeholder:"grpcs://HOST:PORT" env:"W17_CONSOLE_ADDR" help:"gRPC endpoint of the console. Optional — falls back to W17_CONSOLE_ADDR, then the console you last logged in to (w17ctl console use), then the binary's compile-time default. A decision file records the console it was written on, and only that console judges it."`
	LockPath  string   `name:"lock" placeholder:"PATH" default:"w17/lock.yaml" help:"Lock file whose pinned targets --generated compares against the console."`
	// PlannerFloor — the project's own floor. The client compares
	// the number the console reports; it never learns what it means.
	PlannerFloor uint32 `name:"planner-floor" placeholder:"N" env:"W17_PLANNER_FLOOR" help:"The lowest planner version (the console's decision vocabulary) this project accepts. Refuses a check planned by a console below it, and with --generated a lock whose pinned migrations a planner below it minted (exit 4). 0 = no floor. A console that predates planner versions reports 0."`
	// ReleasedLock — without it the floor judged the heads
	// only, so a migration minted between two releases below the head
	// deployed unjudged.
	ReleasedLock string `name:"released-lock" placeholder:"PATH" env:"W17_RELEASED_LOCK" help:"With --generated and --planner-floor (refused without them): the lock of the last release (e.g. git show <release-tag>:w17/lock.yaml > released.yaml). The floor then judges EVERY migration this release adds after that lock's pins, not only the heads. Without it only the heads are judged."`
}

func (c *CheckCmd) Run() error {
	if c.Write && c.Rewrite {
		return fmt.Errorf("migrate check: --write and --rewrite are alternatives — --rewrite already writes every file fresh")
	}
	// The released lock feeds the --generated gate's planner floor and
	// nothing else; anywhere else it was read by nobody, and a pipeline
	// believing every migration of the release judged got the heads only, or
	// nothing.
	if c.ReleasedLock != "" && (!c.Generated || c.PlannerFloor == 0) {
		return fmt.Errorf("migrate check: --released-lock (W17_RELEASED_LOCK) is read only by the release gate's planner floor — pass it together with --generated and --planner-floor, or drop it")
	}
	src := &GenerateCmd{Protos: c.Protos, ProjectID: c.ProjectID, Console: c.Console}
	if err := src.deriveFromProject(); err != nil {
		return err
	}
	root, err := core.FindProjectRoot()
	if err != nil {
		return fmt.Errorf("migrate check: not inside a w17 project: %w", err)
	}
	dir := filepath.Join(root, migdecisions.Dir)
	args := schema.SchemaPushArgs{Protos: src.Protos, Imports: src.Imports, ProjectID: src.ProjectID, Console: src.Console}
	// Planned against this line's own lock, not the console's newest schema:
	// a release line behind another that minted later (main behind next) is
	// not told to undo what that line added. A console that predates the
	// field plans against its newest schema, as before.
	if args.BaseMigrationIDs, err = lockPins(c.LockPath); err != nil {
		return err
	}

	// --rewrite plans WITHOUT the files and deletes them only once the
	// console has answered and repair has accepted the answer: deleting first
	// lost every choice when the console was unreachable, or predated finding
	// ids, which repair refuses to write against.
	var st *schema.DecisionState
	if c.Rewrite {
		st, err = schema.ResolveDecisionFiles(root, args, nil)
	} else {
		st, err = schema.ResolveDecisions(root, args)
	}
	var refused *schema.RefusedDecisionsError
	if errors.As(err, &refused) {
		// A file the console refuses is a file to tidy (exit 3), named — not
		// a console failure (exit 1).
		var paths []string
		for _, f := range refused.Files {
			paths = append(paths, rel(root, f.Path))
		}
		return checkExitError{exitTidyDecisions, fmt.Sprintf("the console refuses a decision in %s: %v — a database owner fixes the file (keep one option the finding offers; a custom: file must hold SQL), or start over with `w17ctl migrate check --rewrite`", strings.Join(paths, ", "), status.Convert(refused.Err).Message())}
	}
	if err != nil {
		return err
	}
	if v := st.Plan.GetPlannerVersion(); c.PlannerFloor > 0 && v < c.PlannerFloor {
		// Its plan may lack a decision a newer planner asks before it mints
		// (2026-11-11: a bare SET NOT NULL) — so nothing it says is a verdict.
		return fmt.Errorf("migrate check: the console reports planner version %d, below this project's floor %d (--planner-floor) — it may plan, without a decision, a change a newer console stops on; check against a console at planner version %d or later", v, c.PlannerFloor, c.PlannerFloor)
	}
	if v := st.Plan.GetPlannerVersion(); v > 0 {
		fmt.Fprintf(core.Stdout, "migrate check: planned by %s (planner version %d)\n", st.Console, v)
	}
	r := assess(root, st)
	r.rewrite = c.Rewrite
	if c.Write || c.Rewrite {
		if err := r.repair(root, dir, st); err != nil {
			return err
		}
	}
	if c.Generated && len(r.open) == 0 && len(r.tidy) == 0 {
		// An unreachable console or a refused token is NOT "not generated":
		// it returns as an error (exit 1), so a pipeline never branches on a
		// network failure as if a mint were missing.
		if r.notGenerated, err = c.notGenerated(st.Plan, src); err != nil {
			return fmt.Errorf("migrate check --generated: compare the lock with the console: %w", err)
		}
	}
	r.print()
	return r.verdict()
}

// report is one check's verdict on the plan and the decision files.
type report struct {
	open      []*w17registrypb.Finding // still needing a decision
	fileFor   map[string]bool          // open findings (by identity) that have a current-base file
	waiting   []migdecisions.File      // undecided files whose finding is open
	consumed  []migdecisions.File      // another base: inert, reported
	deletable []migdecisions.File      // --write removes: stale, redundant, undecided with no finding, made for another change
	// replaced: deletable files made for a different change of a key that is
	// open now (or without an id) — quoted in the file --write writes for the
	// same key AND table (migdecisions.ReplacedFor), so the owner sees what was chosen before.
	replaced []migdecisions.File
	tidy     []string        // what keeps the check at 3, one line each
	byWrite  map[string]bool // tidy lines --write settles
	byHand   bool            // some tidy item only a person (or --rewrite) can settle
	written  []string
	removed  []string
	changed  []string // connections a push would migrate
	// rewrite: repair deletes every decision file first (--rewrite), once
	// the console's answer has been accepted.
	rewrite bool
	// elsewhere: the consoles files were decided on that are not this one —
	// only they can judge those files.
	elsewhere []string
	// notGenerated lists why --generated fails.
	notGenerated []string
	base         string
	commit       string
	branch       string
	root         string
}

// fixable records a tidy line --write settles by deleting f.
func (r *report) fixable(f migdecisions.File, line string) {
	r.deletable = append(r.deletable, f)
	r.tidy = append(r.tidy, line)
	r.byWrite[line] = true
}

// replace records a file --write deletes and asks again for: it was made for
// a different change of a key that is open now, or it records no change
// at all.
func (r *report) replace(f migdecisions.File, line string) {
	r.fixable(f, line)
	r.replaced = append(r.replaced, f)
}

func assess(root string, st *schema.DecisionState) *report {
	r := &report{fileFor: map[string]bool{}, byWrite: map[string]bool{},
		changed: st.Plan.GetChangedConnections(), base: st.Base, root: root}
	r.commit, r.branch = gitShortHead(root), storageclient.GitCurrentBranchFn()
	r.open = st.Plan.GetFindings()
	r.consumed = st.Consumed
	// A file answers an open question only when it was made for THAT change:
	// same key AND same finding id. Two tables sharing a bare name share
	// a key and differ by id.
	open := map[string]bool{}
	for _, f := range r.open {
		open[migdecisions.FindingIdent(f)] = true
	}
	var current []migdecisions.File
	for _, f := range st.Files {
		if st.Current(f) {
			current = append(current, f)
			if open[f.Ident()] && !f.Unbound {
				r.fileFor[f.Ident()] = true
			}
		}
	}
	for _, f := range st.Files {
		p := rel(root, f.Path)
		switch {
		case st.OnAnotherConsole(f):
			// Its base is another console's: this one cannot say whether a
			// release consumed it, so nothing here judges or deletes it.
			r.byHand = true
			r.elsewhere = append(r.elsewhere, f.Console)
			r.tidy = append(r.tidy, fmt.Sprintf("%s: was decided on console %s, and this check asked %s — check it there: `w17ctl migrate check --console %s` (nothing here judges or deletes it)", p, f.Console, st.Console, f.Console))
		case f.Base != "" && !st.Current(f):
			// consumed — reported by print, never a failure
		case f.Unbound && st.ForAnotherChange(f):
			r.replace(f, fmt.Sprintf("%s: records no `id:`, so it cannot say which change of %s it decides — it could approve a different one than the change open now; `w17ctl migrate check --write` asks again", p, f.Key))
		case f.Unbound:
			r.fixable(f, fmt.Sprintf("%s: records no `id:` and no change of %s needs a decision any more — `w17ctl migrate check --write` deletes it", p, f.Key))
		case f.Undecided && open[f.Ident()]:
			r.waiting = append(r.waiting, f)
		case f.Undecided && st.ForAnotherChange(f):
			r.replace(f, fmt.Sprintf("%s: waits for a choice on a different change of %s than the one open now — `w17ctl migrate check --write` asks again", p, f.Key))
		case f.Undecided:
			r.fixable(f, fmt.Sprintf("%s: waits for a choice on %s, which no change needs any more — delete it", p, f.Key))
		case f.Problem != "":
			r.byHand = true
			r.tidy = append(r.tidy, fmt.Sprintf("%s: %s — fix it by hand, or start over with `w17ctl migrate check --rewrite`", p, f.Problem))
		}
	}
	for _, f := range st.Stale {
		if st.ForAnotherChange(f) {
			was := ""
			if f.Change != "" {
				was = " (" + f.Change + ")"
			}
			r.replace(f, fmt.Sprintf("%s: decides a different change of %s%s than the one open now, so it is NOT applied — `w17ctl migrate check --write` asks again", rel(root, f.Path), f.Key, was))
			continue
		}
		r.fixable(f, fmt.Sprintf("%s: decides %s, which no change needs any more — delete it", rel(root, f.Path), f.Key))
	}
	redundant, conflicting := migdecisions.Duplicates(current)
	for _, g := range redundant {
		for _, f := range g[1:] {
			r.fixable(f, fmt.Sprintf("%s: a second file deciding %s the same way — delete it", rel(root, f.Path), f.Key))
		}
	}
	for _, g := range conflicting {
		var paths []string
		for _, f := range g {
			paths = append(paths, fmt.Sprintf("%s (%s)", rel(root, f.Path), f.Flag()))
		}
		r.byHand = true
		r.tidy = append(r.tidy, fmt.Sprintf("%s is decided differently in %d files — a database owner keeps ONE: %s", g[0].Key, len(g), strings.Join(paths, ", ")))
	}
	return r
}

// repair applies --write / --rewrite: deletes the consumed files and every
// file nothing needs, then writes a file for each open finding without one.
// Conflicts, broken files and undecided files whose question is open stay:
// they hold a person's choice, or the question waiting for one.
func (r *report) repair(root, dir string, st *schema.DecisionState) error {
	// A file must say which CHANGE it decides. A console that does not
	// identify its findings predates that; a file written from it could
	// approve a different change of the same column later, so write
	// none rather than one (and delete nothing more: --write's deletions
	// wait for a console that can say what replaces them).
	for _, f := range r.open {
		if f.GetFindingId() == "" {
			return fmt.Errorf("migrate check --write: the console does not identify the change behind %s (its findings carry no finding_id — it predates decisions bound to a change); update the console, then run this again", f.GetDecideKey())
		}
	}
	if r.rewrite {
		// Files decided on another console stay: their base is that
		// console's, and starting over here cannot re-ask them.
		gone, err := removeAll(dir, st.OnAnotherConsole)
		if err != nil {
			return err
		}
		for _, p := range gone {
			r.removed = append(r.removed, rel(root, p))
		}
	}
	for _, f := range append(append([]migdecisions.File(nil), r.consumed...), r.deletable...) {
		if err := os.Remove(f.Path); err != nil && !os.IsNotExist(err) {
			return err
		}
		r.removed = append(r.removed, rel(root, f.Path))
	}
	r.consumed, r.deletable = nil, nil
	var keep []string
	for _, t := range r.tidy {
		if r.byWrite[t] {
			continue
		}
		keep = append(keep, t)
	}
	r.tidy = keep
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	now := time.Now()
	for _, f := range r.open {
		ident := migdecisions.FindingIdent(f)
		if r.fileFor[ident] {
			continue
		}
		p := filepath.Join(dir, migdecisions.FileName(now, r.commit, ident))
		if err := os.WriteFile(p, migdecisions.RenderOn(f, st.Base, core.NormalizeConsoleAddr(st.Console), r.commit, r.branch, migdecisions.ReplacedFor(f, r.replaced)...), 0o644); err != nil {
			return err
		}
		r.fileFor[ident] = true
		r.written = append(r.written, rel(root, p))
		if written, rerr := migdecisions.Load(dir); rerr == nil {
			for _, w := range written {
				if w.Path == p {
					r.waiting = append(r.waiting, w)
				}
			}
		}
	}
	return nil
}

// notGenerated is the release gate: a change no stored migration covers, or
// a lock that does not pin the console's latest migration — id AND content
// digest — per connection. Errors are infrastructure, not drift.
func (c *CheckCmd) notGenerated(plan *w17registrypb.PushSchemaResponse, src *GenerateCmd) ([]string, error) {
	var out []string
	for _, conn := range plan.GetChangedConnections() {
		out = append(out, fmt.Sprintf("%s: the proto has changes no stored migration covers — run `w17ctl migrate generate`", conn))
	}
	if len(out) > 0 {
		return out, nil
	}
	return lockBehindConsole(src.Console, src.ProjectID, c.LockPath, c.PlannerFloor, c.ReleasedLock, plan.GetPlannedAtLock())
}

func (r *report) print() {
	w := core.Stdout
	for _, p := range r.removed {
		fmt.Fprintf(w, "removed %s\n", p)
	}
	for _, p := range r.written {
		fmt.Fprintf(w, "wrote   %s\n", p)
	}
	for _, f := range r.consumed {
		fmt.Fprintf(w, "decision consumed by an earlier release (inert): %s — `w17ctl migrate check --write` deletes it\n", rel(r.root, f.Path))
	}
	if len(r.changed) > 0 && len(r.open) == 0 {
		fmt.Fprintf(w, "migrate check: a release would generate migrations for: %s\n", strings.Join(r.changed, ", "))
	}
	if len(r.open) == 0 && len(r.tidy) == 0 && len(r.notGenerated) == 0 {
		if len(r.changed) == 0 {
			fmt.Fprintln(w, "migrate check: ok — the proto matches the stored schema; nothing to generate")
		} else {
			fmt.Fprintln(w, "migrate check: ok — nothing needs a decision")
		}
	}
	for _, f := range r.open {
		where := "no decision file yet — `w17ctl migrate check --write`"
		if r.fileFor[migdecisions.FindingIdent(f)] {
			where = "decision file waiting for a database owner to keep ONE option"
		}
		fmt.Fprintf(w, "needs a decision: %s%s — %s (%s)\n", f.GetDecideKey(), r.tableNote(f), f.GetRationale(), where)
	}
	for _, t := range r.tidy {
		fmt.Fprintf(w, "decision file: %s\n", t)
	}
	for _, n := range r.notGenerated {
		fmt.Fprintf(w, "not generated: %s\n", n)
	}
	writeStepSummary(r)
}

// tableNote names f's table when another open finding shares its key — two
// tables with one bare name — so the two questions read apart.
func (r *report) tableNote(f *w17registrypb.Finding) string {
	if f.GetTableFqn() == "" {
		return ""
	}
	for _, o := range r.open {
		if o != f && o.GetDecideKey() == f.GetDecideKey() {
			return " (table " + f.GetTableFqn() + ")"
		}
	}
	return ""
}

// tidyAdvice names what gets out of exit 3 for THIS state: --write when it
// can settle everything left, otherwise the person (or --rewrite).
func (r *report) tidyAdvice() string {
	if len(r.elsewhere) > 0 {
		return "some were decided on another console — run the check there (`w17ctl migrate check --console " + r.elsewhere[0] + "`); nothing here judges or deletes them"
	}
	if r.byHand {
		return "a database owner settles them (keep ONE decision per change, fix broken files), or start over with `w17ctl migrate check --rewrite`; then commit " + migdecisions.Dir
	}
	return "run `w17ctl migrate check --write` and commit " + migdecisions.Dir
}

func (r *report) verdict() error {
	switch {
	case len(r.tidy) > 0:
		return checkExitError{exitTidyDecisions, "decision files in " + migdecisions.Dir + " need tidying — " + r.tidyAdvice()}
	case len(r.open) > 0:
		for _, f := range r.open {
			if !r.fileFor[migdecisions.FindingIdent(f)] {
				return checkExitError{exitNeedsDecision, fmt.Sprintf("%d schema change(s) need a decision — run `w17ctl migrate check --write`, commit %s, and have a database owner keep ONE option in each file", len(r.open), migdecisions.Dir)}
			}
		}
		return checkExitError{exitNeedsDecision, fmt.Sprintf("%d decision file(s) in %s are waiting for a database owner to keep ONE option each", len(r.open), migdecisions.Dir)}
	case len(r.notGenerated) > 0:
		return checkExitError{exitNotGenerated, "migrations are not generated for this proto — run `w17ctl migrate generate` and commit w17/lock.yaml"}
	}
	return nil
}

// writeStepSummary appends a markdown report to $GITHUB_STEP_SUMMARY when a
// GitHub Actions job provides one — the job page is where a PR author looks.
func writeStepSummary(r *report) {
	path := os.Getenv("GITHUB_STEP_SUMMARY")
	if path == "" {
		return
	}
	var b strings.Builder
	b.WriteString("### w17 migrate check\n\n")
	switch {
	case len(r.tidy) > 0:
		b.WriteString("❌ **Decision files need tidying** — " + r.tidyAdvice() + ".\n\n")
		for _, t := range r.tidy {
			b.WriteString("- " + t + "\n")
		}
	case len(r.open) > 0:
		b.WriteString("❌ **Schema changes need a database owner's decision.**\n\n")
		for _, f := range r.open {
			next := "no decision file yet — run `w17ctl migrate check --write` and commit `" + migdecisions.Dir + "`"
			if r.fileFor[migdecisions.FindingIdent(f)] {
				next = "its decision file waits for a database owner to keep ONE option"
			}
			fmt.Fprintf(&b, "- `%s`%s — %s (%s)\n", f.GetDecideKey(), r.tableNote(f), f.GetRationale(), next)
		}
	case len(r.notGenerated) > 0:
		b.WriteString("❌ **Migrations are not generated for this proto.** Run `w17ctl migrate generate` and commit `w17/lock.yaml`.\n\n")
		for _, n := range r.notGenerated {
			b.WriteString("- " + n + "\n")
		}
	default:
		b.WriteString("✅ Nothing needs a decision.")
		if len(r.changed) > 0 {
			b.WriteString(" A release generates migrations for: " + strings.Join(r.changed, ", ") + ".")
		}
		b.WriteString("\n")
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_, _ = f.WriteString(b.String() + "\n")
}

// removeAll deletes every decision file (not the directory, and nothing that
// is not a .yaml decision) except those keep reports.
func removeAll(dir string, keep func(migdecisions.File) bool) ([]string, error) {
	files, err := migdecisions.Load(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, f := range files {
		if keep(f) {
			continue
		}
		if err := os.Remove(f.Path); err != nil && !os.IsNotExist(err) {
			return out, err
		}
		out = append(out, f.Path)
	}
	sort.Strings(out)
	return out, nil
}

func gitShortHead(root string) string {
	cmd := exec.Command("git", "rev-parse", "--short", "HEAD")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func rel(root, p string) string {
	if r, err := filepath.Rel(root, p); err == nil {
		return r
	}
	return p
}

// lockBehindConsole names every connection whose lock target is not the
// console's latest migration for it — generated, but the lock carrying the
// pin was not committed (or was overwritten). Migrations come back in stored
// order, so the last one per connection is its head; a squash appends its
// baseline at the end, so that holds after one too.
//
// floor > 0 also names every migration a planner below it minted
// (Migration.planner_version, 0 = a console that predates it): it may lack a
// decision the project requires its planner to ask. Judged
// is what this release adds. With releasedLock (the lock of the last
// release) that is every live migration after its pin on the connection —
// two pushes between releases put one below the head. Without it, the
// newest one only, as before. A push-raw body is
// never judged: no planner decided it, so its 0 says nothing, and `migrate
// replace` — the repair the refusal names — refuses one. In the
// heads-only mode the newest PLANNED migration stands in for a raw head.
//
// atLock (the dry run planned against this lock, PushSchemaResponse.
// planned_at_lock) accepts a pin below the console's latest: another release
// line minted after this lock, and the dry run already proved the proto has
// nothing this lock lacks. Without it — a console that ignores the lock's
// pins — a pin behind the latest still means a lock nobody committed.
func lockBehindConsole(console, projectID, lockPath string, floor uint32, releasedLock string, atLock bool) ([]string, error) {
	lk, err := lockfile.Load(lockPath)
	if err != nil {
		return nil, err
	}
	pinned := map[string]lockfile.Connection{}
	for _, c := range lk.Connections {
		pinned[c.Name] = c
	}
	var released map[string]string
	if floor > 0 && releasedLock != "" {
		rl, err := lockfile.Load(releasedLock)
		if err != nil {
			return nil, fmt.Errorf("--released-lock: %w", err)
		}
		released = map[string]string{}
		for _, c := range rl.Connections {
			released[c.Name] = c.TargetMigrationID
		}
	}
	addr, err := core.ResolveConsoleAddr(console)
	if err != nil {
		return nil, err
	}
	cl, conn, err := core.DialProjectRegistry(addr)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := cl.ListMigrations(ctx, &w17registrypb.ListMigrationsRequest{ProjectId: projectID})
	if err != nil {
		return nil, err
	}
	history := map[string][]*w17registrypb.Migration{}
	for _, m := range resp.GetMigrations() {
		history[m.GetConnection()] = append(history[m.GetConnection()], m)
	}
	var out []string
	// A pin the console has no history for is judged too: a lock entry left
	// behind by a connection rename passed here and failed only at the
	// deploy's fetch. A connection that pins nothing
	// has nothing to deploy.
	for _, c := range lk.Connections {
		if _, known := history[c.Name]; !known && c.TargetMigrationID != "" {
			out = append(out, fmt.Sprintf("%s: the lock pins %s, but the console lists no migration for this connection — a renamed or removed connection? run `w17ctl migrate generate` and commit the lock it writes", c.Name, c.TargetMigrationID))
		}
	}
	conns := make([]string, 0, len(history))
	for c := range history {
		conns = append(conns, c)
	}
	sort.Strings(conns)
	// Id AND digest: the deploy verifies the artefact against the pinned
	// digest, so a right id with an empty or stale digest pins nothing.
	for _, c := range conns {
		hist := history[c]
		got := pinned[c]
		if got.TargetMigrationID == "" {
			out = append(out, fmt.Sprintf("%s: the lock pins no migration, the console's latest is %s — commit the lock `migrate generate` wrote", c, hist[len(hist)-1].GetId()))
			continue
		}
		// The pin need not be the console's latest: another release line
		// (next) may have minted after this one's (main) lock, and the dry
		// run above planned against this lock. It must be a live migration
		// the console lists, with the digest it holds; the history judged
		// below ends at it.
		at := -1
		for i, m := range hist {
			if m.GetId() == got.TargetMigrationID {
				at = i
			}
		}
		if at < 0 {
			out = append(out, fmt.Sprintf("%s: the lock pins %s, which the console does not list for this connection (its latest is %s) — commit the lock `migrate generate` wrote", c, got.TargetMigrationID, hist[len(hist)-1].GetId()))
			continue
		}
		if !atLock && at != len(hist)-1 {
			out = append(out, fmt.Sprintf("%s: the lock pins %s, the console's latest is %s — commit the lock `migrate generate` wrote", c, got.TargetMigrationID, hist[len(hist)-1].GetId()))
			continue
		}
		h := hist[at]
		hist = hist[:at+1]
		switch {
		case h.GetSupersededBy() != "":
			out = append(out, fmt.Sprintf("%s: the lock pins %s, which %s superseded — commit the lock `migrate generate` (or `migrate replace`) wrote", c, h.GetId(), h.GetSupersededBy()))
			continue
		case got.TargetContentSha256 != h.GetContentSha256():
			out = append(out, fmt.Sprintf("%s: the lock pins %s with digest %q, the console's is %q — commit the lock `migrate generate` wrote", c, h.GetId(), got.TargetContentSha256, h.GetContentSha256()))
			continue
		}
		if floor == 0 {
			continue
		}
		judged, err := migrationsThisReleaseAdds(c, hist, released)
		if err != nil {
			return nil, err
		}
		for _, m := range judged {
			if m.GetPlannerVersion() >= floor {
				continue
			}
			line := fmt.Sprintf("%s: %s was minted by planner version %d, below this project's floor %d — it may lack a decision a newer planner asks (a drop, a narrowing, a NOT NULL); review it, and if no environment applied it yet, repair it with `w17ctl migrate replace` on a console at planner version %d or later", c, m.GetId(), m.GetPlannerVersion(), floor, floor)
			if released == nil {
				line += " (shipped in an earlier release? pass --released-lock with that release's lock, and only what this release adds is judged)"
			}
			out = append(out, line)
		}
	}
	return out, nil
}

// migrationsThisReleaseAdds is what the planner floor judges on one
// connection's history (stored order): with the last release's pins, every
// live migration after the released one; without them, the newest live one.
// Push-raw bodies are left out either way — no planner decided them.
func migrationsThisReleaseAdds(conn string, hist []*w17registrypb.Migration, released map[string]string) ([]*w17registrypb.Migration, error) {
	planned := func(m *w17registrypb.Migration) bool { return m.GetSupersededBy() == "" && !m.GetRaw() }
	if released == nil {
		for i := len(hist) - 1; i >= 0; i-- {
			if planned(hist[i]) {
				return hist[i : i+1], nil
			}
		}
		return nil, nil
	}
	from := 0
	if id := released[conn]; id != "" {
		from = -1
		for i, m := range hist {
			if m.GetId() == id {
				from = i + 1
				break
			}
		}
		if from < 0 {
			return nil, fmt.Errorf("--released-lock pins %s on %s, which the console does not list for it — pass the lock of a release of this project", id, conn)
		}
	}
	var out []*w17registrypb.Migration
	for _, m := range hist[from:] {
		if planned(m) {
			out = append(out, m)
		}
	}
	return out, nil
}

// lockPins are the migrations the lock at path pins, one per connection; nil
// when there is no lock yet (a project's first generate writes it).
func lockPins(path string) ([]string, error) {
	if path == "" {
		return nil, nil
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	lk, err := lockfile.Load(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, c := range lk.Connections {
		if c.TargetMigrationID != "" {
			out = append(out, c.TargetMigrationID)
		}
	}
	return out, nil
}
