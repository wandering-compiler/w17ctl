package migrate

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc"

	"github.com/wandering-compiler/w17ctl/internal/core"
	"github.com/wandering-compiler/w17ctl/internal/docker"
	"github.com/wandering-compiler/w17ctl/internal/lockfile"
	"github.com/wandering-compiler/w17ctl/internal/schema"
	w17registrypb "github.com/wandering-compiler/sdk/go/pb/w17registry"
)

// Cmd is the single `w17ctl migrate` parent — every
// migration-related verb lives here:
//
//	migrate generate   — compile the proto schema + push it to the
//	                     console, which plans + stores the SQL
//	                     migrations and pins the lock target
//	migrate list       — browse stored migration history (console)
//	migrate push-raw   — push a hand-authored YAML body (escape hatch)
//	migrate reset      — DEV-ONLY destructive recreate: drop the DB,
//	                     discard the console's migration history, and
//	                     push a fresh baseline
//	migrate verify-history — ask whether the recorded history reproduces
//	                     the stored schema (the clean-gate; read-only)
//	migrate squash     — freeze a change request with its migrations:
//	                     collapse the history into one baseline the
//	                     collapsed rows point at (they are KEPT, which
//	                     is what separates this from reset)
//	migrate replace    — repair a stored migration that cannot apply:
//	                     supersede it (kept) and every later one on its
//	                     connection, store one replacement planned from
//	                     the schema before it, re-pin the lock
//
// FETCH, APPLY AND ROLLBACK ARE NOT HERE. They belong to the generated binary
// that owns the database — see the note at the top of apply.go. This client
// generates migrations; it does not write to a database.
//
// The console is the single source of truth: it diffs the schema and
// emits the migrations. The old offline migrator tools (a local SQL
// `generate`, `verify`, `inspect`) are gone — there is no offline
// migration pipeline; `migrate generate` always goes through the
// console.
type Cmd struct {
	Generate      GenerateCmd      `cmd:"" help:"Compile the proto schema and push it to the console, which plans + stores the SQL migrations and pins the lock target. Run it ONCE, when the schema is settled and you are opening a PR — not after every proto edit. During development the local database is kept in step by 'w17ctl stack build', which writes no migration; running generate per change produces a history of round-trips instead of a record of decisions."`
	List          ListCmd          `cmd:"" help:"List migrations stored on the console for a project. Optional connection-name filter + pagination."`
	PushRaw       PushRawCmd       `cmd:"" name:"push-raw" help:"Push a hand-authored YAML data migration body for a KEY-VALUE connection (Redis, S3: ADD/REMOVE/RENAME/TRANSFORM_FIELD). For a SQL database's rows, push-data."`
	PushData      PushDataCmd      `cmd:"" name:"push-data" help:"Push a DQL data migration — a data fix in DQL over the models (UPDATE billing.Invoice SET … WHERE …), from a YAML file (connection, description, statements). The console compiles it to the connection's SQL and stores it in the history: every deployed environment applies it, in order. Try it first with try-data."`
	TryData       TryDataCmd       `cmd:"" name:"try-data" help:"Run a DQL data migration file against a database in ONE transaction and report the rows each statement affects, then roll back (--commit keeps it). The local stack's store, or W17_TARGET_<CONNECTION> (a dump loaded anywhere). Stores nothing on the console."`
	Status        StatusCmd        `cmd:"" help:"Show each connection's pinned target migration + how many fetched artifacts are on disk. Offline, read-only."`
	Reset         ResetCmd         `cmd:"" help:"DEV-ONLY destructive recreate (pre-prod): drop the local DB volume, discard the project's migration history on the console, and derive a fresh baseline from the proto. ⚠️ Loses ALL data + every hand-authored data migration; not stage-gated."`
	VerifyHistory VerifyHistoryCmd `cmd:"" name:"verify-history" help:"Ask the console whether this project's recorded migration history reproduces its stored schema — the clean-gate. Read-only. Answers consistent / drifted / unknown; unknown means no evidence (a project pushed before revisions were recorded), not drift."`
	Check         CheckCmd         `cmd:"" help:"What would 'migrate generate' do now? Plans the current proto on the console WITHOUT storing anything, with the decisions in w17/migrate-decisions/. Exit 0 = nothing to decide; 2 = a change needs a decision (--write creates the file to decide in); 3 = decision files need tidying (--write, or --rewrite to start over); 4 = with --generated, the proto has changes not generated or not pinned in the lock. Safe for every member and every PR: it mints nothing."`
	Squash        SquashCmd        `cmd:"" help:"Freeze a change request together with its migrations: collapse the project's history into one baseline the collapsed migrations point at. Unlike reset the rows are KEPT, and a deployment already at the old head records the baseline without running it."`
	Replace       ReplaceCmd       `cmd:"" help:"Repair a stored migration that cannot apply (a deploy stopped on it): supersede it and every later migration on its connection (KEPT, never served again), store one replacement the console plans from the schema before it, and re-pin the lock. Only for a migration NO environment applied — '--confirm-not-applied' states it, and the console refuses one a database last reported applied."`
}

// GenerateCmd backs `w17ctl migrate generate` — the compiled-IR
// push to the console (formerly `w17ctl schema create/update`). It
// auto-detects create vs update by probing whether the project already
// has a stored schema, so the caller never picks the mode by hand;
// --initial forces the initial (create) push. The push machinery lives
// in internal/schema (RunSchemaPush).
type GenerateCmd struct {
	Protos     []string `name:"proto" short:"p" placeholder:"PROTO" help:"Path to a .proto schema. Repeatable. Empty = every .proto under the project's proto root, the same tree codegen compiles."`
	Imports    []string `name:"import" short:"I" placeholder:"DIR" help:"IGNORED — the console compiles the IR and resolves imports from the uploaded proto tree. Kept so existing scripts do not break; it warns."`
	ProjectID  string   `name:"project" placeholder:"ID" env:"W17_PROJECT_ID" help:"Project identifier. Empty = project_id from w17/lock.yaml, which is where it already is."`
	Console    string   `name:"console" placeholder:"grpcs://HOST:PORT" env:"W17_CONSOLE_ADDR" help:"gRPC endpoint of the console MigrationRegistry. Optional — falls back to the console you are logged in to, then the binary's compile-time default."`
	LockPath   string   `name:"lock" placeholder:"PATH" default:"w17/lock.yaml" help:"Path to the lock file. Created/updated with target_migration_id pinned to each connection's latest stored migration after a successful push."`
	NoLock     bool     `name:"no-lock" help:"Skip the lock-file write (advanced/script use; the default writes the lock so the consuming repo commit can pin the deploy target)."`
	Initial    bool     `name:"initial" help:"Force initial-schema (create) mode; errors if the project already has a schema. Default auto-detects: create when no schema exists yet, else update + diff against the stored revision."`
	Decide     []string `name:"decide" placeholder:"DECISION" help:"Resolve a NEEDS_CONFIRM finding so the push isn't blocked. Form: <table>.<col>[:<axis>]=<strategy> (e.g. users.age=drop_and_create) or =custom:<sql-file> for a CUSTOM_MIGRATION body. Repeatable; the console parses + applies them."`
	Initiative string   `name:"initiative" placeholder:"ID" help:"Change-request (initiative) id these migrations belong to. Empty = the initiative of the current git branch, the same one 'w17ctl initiative current' shows. What 'w17ctl migrate squash --initiative' later collapses."`
}

// deriveFromProject fills --project and --proto from the project the command
// is standing in.
//
// Both flags used to be required, while `AGENTS.md` and the README showed the
// command bare — it is step 6 of the canonical workflow, so every new project
// met it on day one. The project id sat in w17/lock.yaml (the flag's own help
// said so), and the proto tree is the one codegen already walks, so the
// operator was retyping answers the tool had. With twenty models the listing
// becomes a script that breaks the next time a file is added.
//
// Explicit flags still win: a caller pushing a SUBSET of the tree is doing it
// on purpose.
func (c *GenerateCmd) deriveFromProject() error {
	if c.ProjectID != "" && len(c.Protos) > 0 {
		return nil
	}
	if c.ProjectID == "" {
		if c.ProjectID = core.LockProjectIDBestEffort(); c.ProjectID == "" {
			return fmt.Errorf("migrate generate: no --project and no project_id in w17/lock.yaml —\n" +
				"  run this inside a w17 project, or pass --project <id>")
		}
	}
	if len(c.Protos) > 0 {
		return nil
	}
	root, err := core.FindProjectRoot()
	if err != nil {
		return fmt.Errorf("migrate generate: no --proto and not inside a w17 project: %w", err)
	}
	protoDir := "proto"
	if lk, lerr := lockfile.Load(filepath.Join(root, "w17", "lock.yaml")); lerr == nil {
		if d := strings.Trim(lk.GeneratedCode.ProtoDir, "/"); d != "" {
			protoDir = d
		}
	}
	protoRoot := filepath.Join(root, protoDir)
	walkErr := filepath.WalkDir(protoRoot, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if !d.IsDir() && strings.HasSuffix(path, ".proto") {
			c.Protos = append(c.Protos, path)
		}
		return nil
	})
	if walkErr != nil {
		return fmt.Errorf("migrate generate: walk %s: %w", protoRoot, walkErr)
	}
	if len(c.Protos) == 0 {
		return fmt.Errorf("migrate generate: no .proto files under %s — pass --proto explicitly", protoRoot)
	}
	sort.Strings(c.Protos)
	// No import path is added. The console compiles the IR from the uploaded
	// proto tree and resolves imports itself; the client-side -I is ignored
	// with a warning (schema.LoadIRBytes) — and adding one here made EVERY
	// derived run print that warning about a flag nobody passed.
	return nil
}

func (c *GenerateCmd) Run() error {
	if err := c.deriveFromProject(); err != nil {
		return err
	}
	args := schema.SchemaPushArgs{
		Protos: c.Protos, Imports: c.Imports, ProjectID: c.ProjectID, Console: c.Console,
		LockPath: c.LockPath, NoLock: c.NoLock,
		Mode:         schema.SchemaPushAuto,
		ForceInitial: c.Initial,
		Decide:       c.Decide,
		Initiative:   c.Initiative,
	}
	root, rootErr := core.FindProjectRoot()
	if rootErr != nil {
		return schema.RunSchemaPush(args)
	}
	if err := schema.ApplyDecisionFiles(root, &args); err != nil {
		return err
	}
	if err := schema.RunSchemaPush(args); err != nil {
		return err
	}
	return schema.ConsumeDecisionFiles(root, c.LockPath, c.Console)
}

// ====================================================================
// `w17ctl migrate reset` — recreate
// ====================================================================
//
// The productized answer to "I'm pre-prod and want to make a breaking
// schema change (e.g. add a required NOT-NULL column) without
// authoring a data-preserving migration." The differ would otherwise
// flag it (engine/risk.go) and demand a `--decide` body; pre-prod, the
// right escape is to blow the schema away and regenerate a fresh
// baseline from the proto.
//
// The command has always been specified as four steps. Three of them
// now exist:
//
//  1. Stage-gate. Refuse once the project is `prod` — reset is a
//     pre-prod-only escape. STILL MISSING: the consuming project's
//     stage isn't carried on the lock, so this is caller discipline.
//     See the TODO below.
//  2. Drop the DB. Today that is the local throwaway-compose case —
//     `docker compose down -v` from the project root. It cannot touch
//     a managed / shared DB; against one, do the drop yourself and
//     pass --local-only=false with a reachable console.
//  3. Clear the migration ledger — `ResetHistory(DISCARD)` on the
//     console's ProjectRegistry. The registry forgets the project's
//     migrations AND its stored schema, and reports the raw
//     (hand-authored) bodies it dropped, because those are the ones no
//     amount of re-deriving from the schema brings back. On a project
//     locked to CI (ci_only) only a machine account may discard its
//     history: the console refuses a person.
//  4. Regenerate a fresh baseline. NOT a second code path: with the
//     history gone, an ordinary push takes its bootstrap (create)
//     route, which is exactly what a project's first push does. Pass
//     --proto and this command runs it for you.
//
// Why the DB drop runs BEFORE the ledger reset, matching the step
// order: a dropped DB with its history intact is a consistent project
// (replaying the history rebuilds it), whereas a forgotten history
// over a live DB is not. Everything checkable — the project id, the
// console address, a round-trip to the console — is verified BEFORE
// the drop, so an unreachable console refuses while the data is still
// there.
//
// TODO(stage): add the step-1 gate once the lock carries a project
// stage. Until then `--yes` is the only thing standing between this
// command and a production database.

// ResetCmd implements `w17ctl migrate reset`.
type ResetCmd struct {
	Yes         bool     `name:"yes" help:"Accept the data loss (drops the DB volume + the console's migration history — ALL data lost, hand-authored data migrations included). Required: without it the command refuses."`
	Force       bool     `name:"force" short:"f" hidden:"" help:"Deprecated — use --yes (--force means overwrite)."`
	Up          bool     `name:"up" help:"After tearing down, bring the stack back up (docker compose up -d) so you land on a clean, empty, running slate."`
	ProjectID   string   `name:"project" placeholder:"ID" env:"W17_PROJECT_ID" help:"Project whose migration history is discarded. Empty = read project_id from the lock."`
	Console     string   `name:"console" placeholder:"grpcs://HOST:PORT" env:"W17_CONSOLE_ADDR" help:"gRPC endpoint of the console ProjectRegistry. Optional — falls back to the console you are logged in to, then the binary's compile-time default."`
	Protos      []string `name:"proto" short:"p" placeholder:"PROTO" help:"Path to a .proto schema. Repeatable. Supplied = the fresh baseline is pushed for you (step 4); omitted = the command stops after the reset and tells you to run 'migrate generate --initial'."`
	Imports     []string `name:"import" short:"I" placeholder:"DIR" help:"IGNORED — the console compiles the IR and resolves imports from the uploaded proto tree. Kept so existing scripts do not break; it warns."`
	LockPath    string   `name:"lock" placeholder:"PATH" default:"w17/lock.yaml" help:"Path to the lock file, re-pinned by the baseline push. Only read when --proto is given."`
	NoLock      bool     `name:"no-lock" help:"Skip the lock-file write on the baseline push. Only read when --proto is given."`
	LocalOnly   bool     `name:"local-only" help:"Tear the local stack + DB volume down WITHOUT touching the console's migration history. The dev-loop escape from before the reset RPC existed — the project keeps its history, so the next apply replays it onto the empty DB."`
	HistoryOnly bool     `name:"history-only" help:"The MIRROR of --local-only: discard the console's migration history and touch NO stack, DB or docker. Needs no project directory, so an operator can run it for a project whose checkout lives on somebody else's machine. ⚠️ Leaves databases holding a schema the console has no history for — the state the step order otherwise avoids — so the project must push a fresh baseline ('w17ctl migrate generate --initial') before it applies anything again."`
}

// docker.RunComposeFn execs `docker compose <args...>` in dir. Package var
// so tests inject a recorder instead of shelling out.

// docker.RunComposeEnvFn is the env-aware compose runner used by `stack up` to
// inject w17ctl's per-machine host-port overrides (and a preset's extra
// env) into the subprocess without touching any .env file. Tests
// override it to capture the env + args.

// projectIDForBanner names the target in the banner, or says it is unset. The
// banner prints BEFORE the --yes check on purpose, so it has to survive the
// case where no id was given — which under --history-only is a refusal, not a
// fallback.
func projectIDForBanner(c *ResetCmd) string {
	if c.ProjectID == "" {
		return "the project (none given — this will refuse)"
	}
	return "project " + c.ProjectID
}

func (c *ResetCmd) Run() error {
	// The two scopes are opposites, and asking for both asks for nothing:
	// --local-only says "no console", --history-only says "no local". A
	// command that silently picked one would destroy half of what the caller
	// thought they were protecting.
	if c.LocalOnly && c.HistoryOnly {
		return fmt.Errorf("--local-only and --history-only are opposites: the first spares the console's history, the second spares the local stack — pass neither to do both")
	}
	// --history-only runs nowhere near a project, so the flags that only mean
	// something inside one are refused rather than ignored. An ignored flag on
	// a destructive command reads as "it was honoured".
	if c.HistoryOnly {
		switch {
		case c.Up:
			return fmt.Errorf("--up brings a local stack back up, and --history-only never took one down")
		case len(c.Protos) > 0:
			return fmt.Errorf("--proto pushes the fresh baseline from a project's proto tree, which --history-only has no checkout for — run 'w17ctl migrate generate --initial' in the project instead")
		}
	}

	// root is only needed by the local half. Resolving it under --history-only
	// would make the flag require the very checkout it exists to work without.
	var root string
	if !c.HistoryOnly {
		var err error
		root, err = core.FindProjectRoot()
		if err != nil {
			return err
		}
	}

	// Loud banner naming everything that dies. It runs before the
	// --force check on purpose: someone who typed the command without
	// the flag should still read what it would have done.
	// DEV-ONLY is true of the local halves and false of --history-only, which
	// exists SO an operator can point it at a deployed console. A banner that
	// says dev-only on a production box either stops the person following the
	// runbook or teaches them that this command's banners can be ignored.
	if c.HistoryOnly {
		fmt.Fprintln(core.Stdout, "⚠️  w17ctl migrate reset --history-only is DESTRUCTIVE and acts on the console you are")
		fmt.Fprintln(core.Stdout, "    pointed at — which for this flag is usually a DEPLOYED one. It loses:")
	} else {
		fmt.Fprintln(core.Stdout, "⚠️  w17ctl migrate reset is DESTRUCTIVE and DEV-ONLY. It loses:")
		fmt.Fprintln(core.Stdout, "      • the local DB volume — ALL data in it (docker compose down -v)")
	}
	if !c.LocalOnly {
		fmt.Fprintln(core.Stdout, "      • the project's migration history on the console, its stored schema with it")
		fmt.Fprintln(core.Stdout, "      • every hand-authored data migration (migrate push-raw) — those bodies are")
		fmt.Fprintln(core.Stdout, "        author-owned and CANNOT be re-derived from the schema; they are counted")
		fmt.Fprintln(core.Stdout, "        and named below before they go")
		fmt.Fprintln(core.Stdout, "      • the ACL permission-id allocation — retired ids are re-handed out, so any")
		fmt.Fprintln(core.Stdout, "        grant issued against the old lock now points somewhere else")
	}
	if c.HistoryOnly {
		fmt.Fprintln(core.Stdout, "    --history-only: no stack, DB or docker is touched. The databases keep a schema")
		fmt.Fprintln(core.Stdout, "    the console no longer has a history for, which is the one state the step order")
		fmt.Fprintln(core.Stdout, "    otherwise avoids — push a fresh baseline (`w17ctl migrate generate --initial`)")
		fmt.Fprintln(core.Stdout, "    before applying anything again.")
	}
	if c.HistoryOnly {
		fmt.Fprintf(core.Stdout, "    There is no project-stage gate yet: NOTHING here checks that %s is not a\n", projectIDForBanner(c))
		fmt.Fprintln(core.Stdout, "    production project. --yes is the only thing between this and one.")
	} else {
		fmt.Fprintln(core.Stdout, "    There is no project-stage gate yet: nothing here checks that this is not prod.")
	}
	fmt.Fprintln(core.Stdout)

	if c.Force {
		core.Deprecated("`migrate reset --force`", "--yes (--force means overwrite; --yes accepts data loss)")
		c.Yes = true
	}
	if !c.Yes {
		if c.HistoryOnly {
			return fmt.Errorf("refusing: `migrate reset --history-only` discards the console's migration history, hand-authored bodies included — pass --yes to confirm")
		}
		return fmt.Errorf("refusing: `migrate reset` drops the DB volume and the console's migration history, and loses ALL data — pass --yes to confirm")
	}

	// The project's primary launcher is the root compose.yaml (the
	// teardown is `docker compose down -v`, no -f, default file
	// resolution). Guard on its presence so we
	// fail clearly outside a generated project rather than running a
	// stray compose.
	if !c.HistoryOnly {
		if _, statErr := os.Stat(filepath.Join(root, "compose.yaml")); statErr != nil {
			return fmt.Errorf("no compose.yaml at project root %s — `migrate reset` only handles the local compose dev loop today (see `migrate reset --help`)", root)
		}
	}

	// --- preflight (before anything is destroyed) --------------------
	//
	// Resolve and CONNECT first. grpc.NewClient is lazy, so a dial alone
	// proves nothing; the ListMigrations round-trip is what proves the
	// console is reachable, the bearer is accepted, and the project is
	// in the caller's org. Doing it after the teardown would mean losing
	// the DB to a reset that was never going to run.
	var registry projectRegistryResetter
	var projectID string
	if !c.LocalOnly {
		projectID = c.ProjectID
		// ⚠️ NO lock fallback under --history-only, and this is the whole
		// reason the branch exists rather than reading like a redundant one.
		//
		// The flag is for an operator wiping a history on the console, run from
		// wherever they happen to be — and "wherever" is often inside SOME w17
		// project. With the fallback, `reset --history-only --yes` with no
		// --project silently discarded whatever project that directory's lock
		// named, exit 0, and the caller had asked about a different one. Proved
		// with a probe before this line existed: the console was asked to wipe
		// the lock's project and the command returned nil.
		//
		// An id that must be TYPED is the only one an operator can be held to.
		if projectID == "" && !c.HistoryOnly {
			projectID = core.LockProjectIDBestEffort()
		}
		if projectID == "" {
			if c.HistoryOnly {
				return fmt.Errorf("no project id: --history-only never reads one from a lock — the directory you are standing in is not the project you are wiping — pass --project")
			}
			return fmt.Errorf("no project id: pass --project, or run inside a project whose lock carries project_id — pass --local-only to tear the stack down WITHOUT resetting the history")
		}

		addr, addrErr := core.ResolveConsoleAddr(c.Console)
		if addrErr != nil {
			return addrErr
		}
		cl, conn, dialErr := core.DialProjectRegistry(addr)
		if dialErr != nil {
			return fmt.Errorf("connect %s: %w", addr, dialErr)
		}
		defer func() { _ = conn.Close() }()

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, probeErr := cl.ListMigrations(ctx, &w17registrypb.ListMigrationsRequest{ProjectId: projectID}); probeErr != nil {
			return fmt.Errorf("console %s is not answering for project %s — nothing was destroyed: %w", addr, projectID, probeErr)
		}
		registry = cl
	}

	// --- step 2: drop the DB ----------------------------------------
	if !c.HistoryOnly {
		fmt.Fprintln(core.Stdout, "tearing down: docker compose down -v")
		if err := docker.RunComposeFn(root, append(docker.FileArgs(root), "down", "-v")...); err != nil {
			return fmt.Errorf("docker compose down -v: %w", err)
		}
	}

	// --- step 3: forget the history ---------------------------------
	if registry != nil {
		if err := resetHistory(registry, projectID); err != nil {
			return err
		}
	}

	if c.Up {
		fmt.Fprintln(core.Stdout, "bringing stack back up: docker compose up -d")
		if err := docker.RunComposeFn(root, append(docker.FileArgs(root), "up", "-d")...); err != nil {
			return fmt.Errorf("docker compose up -d: %w", err)
		}
	}

	// --- step 4: the fresh baseline ---------------------------------
	if c.LocalOnly {
		fmt.Fprintln(core.Stdout, "done (--local-only: the console's migration history is UNTOUCHED).")
		// `fetch` + `apply` live in the GENERATED binary, not here — they moved
		// there when migrations did, and this line kept naming w17ctl. An
		// adopter went looking for `w17ctl migrate fetch` and found no such
		// command.
		fmt.Fprintln(core.Stdout, "Next: replay the existing history onto the empty DB with your generated")
		fmt.Fprintln(core.Stdout, "server binary's fetch + apply commands (w17ctl plans migrations; the")
		fmt.Fprintln(core.Stdout, "binary that owns the database applies them).")
		return nil
	}
	if c.HistoryOnly {
		fmt.Fprintln(core.Stdout, "done (--history-only: no stack, DB or docker was touched).")
		// Said to the OPERATOR, who is not the person who will run the next
		// command: this half cannot be finished from here, and a project left
		// with no history is a project that refuses to apply.
		fmt.Fprintln(core.Stdout, "Next, IN THE PROJECT: `w17ctl migrate generate --initial --proto <file>` — until a")
		fmt.Fprintln(core.Stdout, "baseline is pushed the console has no history for this project, so fetch has")
		fmt.Fprintln(core.Stdout, "nothing to serve and the databases still hold the old schema.")
		return nil
	}
	if len(c.Protos) == 0 {
		fmt.Fprintln(core.Stdout, "done. Next: `w17ctl migrate generate --initial --proto <file>` to derive the fresh")
		fmt.Fprintln(core.Stdout, "baseline, then fetch + apply it with your generated server binary.")
		return nil
	}

	fmt.Fprintln(core.Stdout, "pushing the fresh baseline")
	// --initial (ForceInitial) rather than letting AUTO probe: after the
	// reset the probe would resolve to create anyway, so asking for it
	// explicitly costs nothing and buys a post-condition — the console
	// refuses an initial push for a project that still has a schema, so
	// this push failing means the reset did not actually clear it.
	if err := schema.RunSchemaPush(schema.SchemaPushArgs{
		Protos: c.Protos, Imports: c.Imports, ProjectID: projectID, Console: c.Console,
		LockPath: c.LockPath, NoLock: c.NoLock,
		Mode:         schema.SchemaPushAuto,
		ForceInitial: true,
	}); err != nil {
		return fmt.Errorf("baseline push after reset: %w", err)
	}

	fmt.Fprintln(core.Stdout, "done. Next: fetch + apply the new baseline with your generated server binary, then re-seed.")
	return nil
}

// projectRegistryResetter is the slice of the ProjectRegistry client the
// reset path uses. Narrowed to two methods so a test can stand one up
// without implementing the whole service.
type projectRegistryResetter interface {
	ListMigrations(ctx context.Context, in *w17registrypb.ListMigrationsRequest, opts ...grpc.CallOption) (*w17registrypb.ListMigrationsResponse, error)
	ResetHistory(ctx context.Context, in *w17registrypb.ResetHistoryRequest, opts ...grpc.CallOption) (*w17registrypb.ResetHistoryResponse, error)
}

// resetHistory runs step 3 and reports what it dropped. The raw bodies are
// NAMED, not just counted: they are the part of a history that cannot be
// re-derived, so an operator has to be able to go find them in version
// control rather than learn the count and nothing else.
func resetHistory(cl projectRegistryResetter, projectID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	resp, err := cl.ResetHistory(ctx, &w17registrypb.ResetHistoryRequest{
		ProjectId: projectID,
		Policy:    w17registrypb.ResetHistoryPolicy_RESET_HISTORY_POLICY_DISCARD,
		// The console refuses without this. --yes is what the operator
		// acknowledged with; this is that acknowledgement crossing the
		// wire, and the code path never reaches here without it.
		AcknowledgeDataLoss: true,
	})
	if err != nil {
		// The DB volume is already gone at this point, so say so — the
		// project is now a live schema-less database against an intact
		// history, and the operator has to know which half ran.
		return fmt.Errorf("reset history for project %s (the DB volume is ALREADY dropped; the console still holds the old history, so re-run this command once the console answers): %w", projectID, err)
	}

	fmt.Fprintf(core.Stdout, "history reset: dropped %d migration(s), %d of them hand-authored\n",
		resp.GetMigrationsDropped(), resp.GetRawMigrationsDropped())
	for _, id := range resp.GetRawMigrationIds() {
		fmt.Fprintf(core.Stdout, "    gone (not re-derivable): %s\n", id)
	}
	if resp.GetRawMigrationsDropped() > 0 {
		fmt.Fprintln(core.Stdout, "    ^ re-push these by hand (`migrate push-raw`) if the new baseline still needs them.")
	}
	return nil
}
