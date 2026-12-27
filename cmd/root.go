// Package cmd is the root of the w17ctl command tree: it registers every
// cmd/<command> subpackage into the kong root and runs it (Run). main.go is
// pure wiring — it only calls cmd.Run. Keeping the assembly + the
// parse/dispatch flow + the per-command lock-integrity guard here (rather than
// in an internal package the cmd/* children would have to be imported back
// into) gives a one-way dependency — cmd → cmd/* → internal — and a
// unit-testable surface without a process exec.
package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/alecthomas/kong"

	admissioncmd "github.com/wandering-compiler/w17ctl/cmd/admission"
	apicmd "github.com/wandering-compiler/w17ctl/cmd/api"
	certs "github.com/wandering-compiler/w17ctl/cmd/certs"
	cicmd "github.com/wandering-compiler/w17ctl/cmd/ci"
	clientcmd "github.com/wandering-compiler/w17ctl/cmd/client"
	codegencmd "github.com/wandering-compiler/w17ctl/cmd/codegen"
	codegenversioncmd "github.com/wandering-compiler/w17ctl/cmd/codegenversion"
	compatcmd "github.com/wandering-compiler/w17ctl/cmd/compat"
	connectioncmd "github.com/wandering-compiler/w17ctl/cmd/connection"
	consolecmd "github.com/wandering-compiler/w17ctl/cmd/console"
	dbcmd "github.com/wandering-compiler/w17ctl/cmd/db"
	deploycmd "github.com/wandering-compiler/w17ctl/cmd/deploy"
	domaincmd "github.com/wandering-compiler/w17ctl/cmd/domain"
	envcmd "github.com/wandering-compiler/w17ctl/cmd/env"
	fixturescmd "github.com/wandering-compiler/w17ctl/cmd/fixtures"
	guidecmd "github.com/wandering-compiler/w17ctl/cmd/guide"
	i18ncmd "github.com/wandering-compiler/w17ctl/cmd/i18n"
	infracmd "github.com/wandering-compiler/w17ctl/cmd/infra"
	initcmd "github.com/wandering-compiler/w17ctl/cmd/init"
	initiativecmd "github.com/wandering-compiler/w17ctl/cmd/initiative"
	keycmd "github.com/wandering-compiler/w17ctl/cmd/key"
	logincmd "github.com/wandering-compiler/w17ctl/cmd/login"
	logoutcmd "github.com/wandering-compiler/w17ctl/cmd/logout"
	migratecmd "github.com/wandering-compiler/w17ctl/cmd/migrate"
	modulecmd "github.com/wandering-compiler/w17ctl/cmd/module"
	orgcmd "github.com/wandering-compiler/w17ctl/cmd/org"
	pentestcmd "github.com/wandering-compiler/w17ctl/cmd/pentest"
	plugincmd "github.com/wandering-compiler/w17ctl/cmd/plugin"
	projectcmd "github.com/wandering-compiler/w17ctl/cmd/project"
	pushcmd "github.com/wandering-compiler/w17ctl/cmd/push"
	reportcmd "github.com/wandering-compiler/w17ctl/cmd/report"
	reviewcmd "github.com/wandering-compiler/w17ctl/cmd/review"
	roadmapcmd "github.com/wandering-compiler/w17ctl/cmd/roadmap"
	sdkcmd "github.com/wandering-compiler/w17ctl/cmd/sdk"
	secrets "github.com/wandering-compiler/w17ctl/cmd/secrets"
	stackcmd "github.com/wandering-compiler/w17ctl/cmd/stack"
	stresscmd "github.com/wandering-compiler/w17ctl/cmd/stress"
	targetcmd "github.com/wandering-compiler/w17ctl/cmd/target"
	templatecmd "github.com/wandering-compiler/w17ctl/cmd/template"
	testcmd "github.com/wandering-compiler/w17ctl/cmd/test"
	uicmd "github.com/wandering-compiler/w17ctl/cmd/ui"
	updatecmd "github.com/wandering-compiler/w17ctl/cmd/update"
	verify "github.com/wandering-compiler/w17ctl/cmd/verify"
	versioncmd "github.com/wandering-compiler/w17ctl/cmd/version"
	whoamicmd "github.com/wandering-compiler/w17ctl/cmd/whoami"
	"github.com/wandering-compiler/w17ctl/internal/core"
	"github.com/wandering-compiler/w17ctl/internal/lockfile"
)

// root is the kong command tree. Each command (`init`, `migrate`, `target`,
// `stack`, …) is a struct field bound to a `cmd/<command>/` package;
// subcommands of a subtree live in that package.
//
// `w17ctl --help` renders with NoExpandSubcommands (see Run), so the top
// level lists only these section commands + their one-line help — it does
// NOT recurse into subcommands. Drill into a section for its verbs, e.g.
// `w17ctl plugin --help`. The fields are still ordered by developer workflow
// (setup → declare → generate → schema → …) so the flat list reads
// top-to-bottom; the `// --- … ---` comments mark those blocks for readers,
// not the help output.
var root struct {
	// --- Getting started (read me first — no project state; safe before init) ---
	Guide   guidecmd.Cmd   `cmd:"" help:"Write AGENTS.md — the coding-agent guide (golden rules, work loop, how to navigate w17/specs) — plus a CLAUDE.md that imports it (@AGENTS.md; never overwrites an existing one), and fetch w17/specs/, the platform reference. Runs in an empty dir before 'init'; --stdout to print, --force to refresh AGENTS.md. 'guide topic <id>' prints one reference topic, 'guide topics [query]' searches w17/specs/INDEX.md (both offline)."`
	Version versioncmd.Cmd `cmd:"" help:"Print this binary's version, commit and build date, plus the console address compiled into it. A released binary reports its release; a locally built one reports \"dev\" rather than inventing a number. --check also asks which release is newest."`
	Update  updatecmd.Cmd  `cmd:"" help:"Upgrade this binary in place. Invokes the canonical installer rather than resolving the release itself — one place knows which release is newest, and it verifies the download against the release's SHA256SUMS. Prereleases are included while this binary is itself one; --stable opts out, --dry-run only reports. --check reports the project's sdk/go and plugins too; --all updates all of them."`

	// --- Authentication (console identity, machine-local ~/.w17/auth.yaml) ---
	// ⚠️ This help names BOTH ways in, and says which one runs by default.
	// It once promised "OAuth (loopback + PKCE), opens a browser" while the
	// client only did email + password — an adopter reported it: someone
	// expecting a browser does not read "Email:" on stdin as normal progress,
	// and someone reading only --help concludes there is no unattended path
	// when there is one. The browser login now exists; the password one stays
	// beside it, and --email / W17_PASSWORD still select it.
	Login   logincmd.Cmd   `cmd:"" help:"Log in to a console. In a terminal it asks how (--method browser|code|password answers); without one it is the browser — w17ctl prints and opens the console's sign-in page (OAuth 2.1, loopback redirect + PKCE) and waits up to 5 minutes for you to approve; --issuer / W17_CONSOLE_OAUTH_ISSUER names the console's web API when it is not https://<console host>. A console without the OAuth server yet falls back to that. --no-browser: email + password in the terminal over gRPC (AuthService.SignIn) for a host without a browser; --email, --password or the W17_PASSWORD env var select it, and --email + W17_PASSWORD make it unattended. Stores the bearer + org memberships in ~/.w17/auth.yaml; a console that binds devices binds the session to this machine's key for that console, ~/.w17/device-<hash>.key (made on first login). 'login grpcs://api.w17.app:50051' (or an enterprise self-host URL)."`
	Logout  logoutcmd.Cmd  `cmd:"" help:"Log out of a console — drop its stored credential from ~/.w17/auth.yaml. Defaults to the active console."`
	Whoami  whoamicmd.Cmd  `cmd:"" help:"Show the stored identity + organizations for the active console (--all for every logged-in console)."`
	Org     orgcmd.Cmd     `cmd:"" help:"Organizations on the active console — list the ones you belong to (list) and pick the default (use <slug>). The default org scopes subsequent commands."`
	Key     keycmd.Cmd     `cmd:"" help:"The device keys that sign the DPoP proofs a console that binds devices asks for — one per console (~/.w17/device-<hash>.key), or the file W17_DPOP_KEY names. 'key public [console]' prints a key's public JWK — what the console needs to issue a machine account's token."`
	Console consolecmd.Cmd `cmd:"" help:"Consoles you are logged into — list them and pick the active one (use <url>). Two are normal: a local console for development, and the one holding the signing key for publishing. 'login' makes whatever it authenticated against active, so this is how it moves back."`

	// --- Project setup ---
	Init       initcmd.Cmd       `cmd:"" help:"Wizard — bootstrap a new w17 project. Prompts for project name + generated-code paths (every prompt has a flag; see 'init --help' for a non-interactive run), registers the project with the console you are logged into, writes a signed w17/lock.yaml. Refuses on existing lock."`
	Connection connectioncmd.Cmd `cmd:"" help:"Connection-level operations — wizard adds a new connection to the project's lock."`
	Domain     domaincmd.Cmd     `cmd:"" help:"Domain-level scaffolding — creates the proto/domains/<NAME>/w17.proto cascade sentinel; --with-example also seeds a four-layer example module."`
	Module     modulecmd.Cmd     `cmd:"" help:"Module-level scaffolding — creates proto/domains/<DOMAIN>/<MODULE>/w17.proto under an existing domain; --with-example also populates the four-layer (queries/mutations/business/types) shape."`
	Template   templatecmd.Cmd   `cmd:"" help:"Print a commented example .proto for one w17 surface (domain|module|types|queries|mutations|business|rest|admin|events|subscribers|rpc|mcp|cli) — a 'show me how to annotate X' reference. Run 'template --list'."`

	// --- Codegen / deploy targets (lock's generated_code[] declarations) ---
	Target targetcmd.Cmd `cmd:"" help:"Declare what codegen emits + how it deploys — the lock's generated_code entries: client (FE clients), grpc-client (Go client pkg), business (business bundle), binary (composed binaries), ci (the build/deploy workflows + e2e CI configs), scale (PROD replicas). All edit the signed lock. See 'target --help'."`

	// --- Partner APIs ---
	Api apicmd.Cmd `cmd:"" help:"Partner APIs — 'publish <domain>/<surface>' records an API's contract in the signed lock, and codegen then refuses a change that breaks it; 'retire' drops the record."`

	// --- Infrastructure (where and how the project is deployed) ---
	Infra infracmd.Cmd `cmd:"" help:"The project's infrastructure — swarm (your own servers), aws-ecs, gcp-cloudrun or azure-containerapps — its environments, edge, TLS, database backups and server setup. init / update prompt; show / remove. The next codegen renders deploy/<env>/."`
	// Deprecated: `target ci` (B35). Hidden; Run warns (cmd/deprecated.go).
	Ci     cicmd.Cmd     `cmd:"" hidden:"" help:"Deprecated — use 'w17ctl target ci' (init / update / show / remove --workflows)."`
	Deploy deploycmd.Cmd `cmd:"" help:"One person's shortcut for an MVP/PoC: mint the migrations, build the images, then ship them over SSH and run the blue/green deploy on a swarm environment's server (no registry), or apply an aws-ecs / gcp-cloudrun / azure-containerapps environment's Terraform. No CI. Always warns; the recommended way is the generated deploy workflow (see 'target --help')."`

	// --- Code generation ---
	// codegen generates EVERYTHING (gRPC stubs + the ACL / eventbus /
	// MCP bundles — it runs those sub-generators internally), and
	// verify checks every committed lock against the proto. The former
	// standalone `acl` / `eventbus` / `mcp` commands are gone: their
	// generation is folded into codegen and their drift checks into
	// verify.
	Codegen codegencmd.Cmd `cmd:"" help:"Generate ALL derived code: Storage-layer Go gRPC handlers + the ACL / eventbus / MCP bundles. Walks parent dirs to the project root (the directory holding w17/), reads w17/lock.yaml, uploads every .proto under proto/ to the console, writes returned files under <root>/<gen_dir>/."`
	Verify  verify.Cmd     `cmd:"" help:"Verify every committed generated lock (ACL + eventbus) still matches the current proto — the CI drift hook paired with codegen. Non-zero exit on drift. Requires console access: the recompute + signature check run server-side (--console / W17_CONSOLE_ADDR)."`
	// admission reads the counters behind the console's codegen gate. It sits
	// next to codegen because it answers a question ABOUT codegen — how much
	// of it the daemon is turning away, and how far its memory cost model has
	// drifted — neither of which the per-decision log lines accumulate.
	Admission admissioncmd.Cmd `cmd:"" help:"Read the console's codegen admission-gate counters: whether the gate is on, its limits, the queue depth right now, decisions by outcome, wait times, and the estimate-vs-observed drift that says when to recalibrate. A console read — takes no project."`

	// --- Schema & migration lifecycle ---
	Push    pushcmd.Cmd    `cmd:"" help:"CI ONLY — push everything (schema + fixtures) and MINT A MIGRATION. Runs from your pipeline on the default branch after tests pass; running it by hand mints a migration for code that may never merge. Your own loop is 'w17ctl stack build', which persists none."`
	Migrate migratecmd.Cmd `cmd:"" help:"Migration surface for a DEPLOYED environment — generate (compile + push schema; console plans the SQL migrations), list history, push a raw body, reset (DEV-only destructive recreate). To change a LOCAL dev database, this is the wrong command: use 'w17ctl stack build', which diff-applies the current proto to the local stores."`
	// Fixtures — fetch a console-rendered fixture seed (parameterized
	// upserts, schema-aware render done server-side) and execute it
	// against a local target store. The thin-client successor to
	// w17migrate's apply-fixtures.
	Fixtures fixturescmd.Cmd `cmd:"" help:"Apply console-rendered fixture seeds (parameterized upserts) to a connection's target store (DSN via W17_TARGET_<CONN> env). See 'fixtures --help'."`

	// --- Console state (server-side, PG-backed) ---
	// Initiatives + snapshots (console v2 part B substrate). Git-sync:
	// the active initiative is derived from the current git branch.
	Initiative initiativecmd.Cmd `cmd:"" help:"Initiatives + snapshots — current / list / show / materialize / push. Git branch → initiative (main/master → trunk); lazy materialize on first push. See 'initiative --help'."`
	// Compat engine surface — semantic diff + policy gate (dev=warn /
	// prod=block breaking). The functions a future console GUI mirrors.
	Compat compatcmd.Cmd `cmd:"" help:"Compatibility report between two snapshots (DB / WIRE / API / EVENT findings + severity) with a dev/prod policy gate. report --base --head, or against-trunk. See 'compat --help'."`
	// Review (PR analog) + environments + prod-mode gate (console v2 part B).
	Review reviewcmd.Cmd `cmd:"" help:"Review flow (PR analog): open / show / approve / merge a set of schema changes. Merge into a prod-mode env blocks BREAKING changes. See 'review --help'."`
	Env    envcmd.Cmd    `cmd:"" help:"Deployment environments + mode (dev/prod). A prod-mode env turns the compat engine's BREAKING verdict into a hard merge block. See 'env --help'."`

	// --- Plugins ---
	Plugin plugincmd.Cmd `cmd:"" help:"Plugin catalog operations — list the console's catalogue, install one into this project (activating it is naming it in (w17.domain).plugins), update it; and for plugin authors dev / gen / sign / render."`
	Client clientcmd.Cmd `cmd:"" help:"Clients of THIRD-PARTY APIs (REST from OpenAPI, SOAP from WSDL): generate / update / list / remove. Each is a signed, generated gRPC client under proto/clients/<name>/. (The project's own frontend clients are 'target client'.)"`

	// --- Secrets & TLS ---
	Sdk            sdkcmd.Cmd            `cmd:"" help:"Public sdk/go operations — move this project onto a new SDK release (update). Needs no local Go toolchain: the require + go.sum hashes are resolved from the module proxy."`
	CodegenVersion codegenversioncmd.Cmd `cmd:"" name:"codegen-version" help:"Pin the codegen engine this project generates with — a release minor (v0.1, always its newest patch) or an exact release candidate. 'update --all' sets it to the minor of the SDK it pins."`
	Secrets        secrets.Cmd           `cmd:"" help:"An environment's secret and environment values, held by the console — the only place they live: set / unset / list / pull them, and fetch them at deploy (each service gets them as environment variables). Also field-key for CRYPTED_SECRET columns."`
	Certs          certs.Cmd             `cmd:"" help:"Fill a directory with a local dev PKI (self-signed CA + CA-signed server leaf) for the internal-mesh TLS switch (W17_INTERNAL_TLS=on). Idempotent — never overwrites existing files. init seeds w17/certs/dev.local/ automatically; use this to refill or to scaffold a prod cert dir's missing material."`

	// --- Issue reports ---
	I18n    i18ncmd.Cmd    `cmd:"" name:"i18n" help:"The translation catalogs: what is translated, what waits for review (fuzzy), what is left. codegen fills them with the sentences your handlers raise (Go, Python, TypeScript or Rust), read on this machine by the SDK's extractor."`
	Pentest pentestcmd.Cmd `cmd:"" help:"Probe a deployed, non-production gateway for the security properties the project's model promises (authentication, link credentials, error bodies, security headers). Exits non-zero on a violated control."`
	Roadmap roadmapcmd.Cmd `cmd:"" help:"w17's roadmap: the features each release is to bring — planned, in progress, shipped. --release narrows it to one."`
	Report  reportcmd.Cmd  `cmd:"" help:"Tell w17 what is wrong, missing or unclear — a security issue, a bug, a docs gap, a feature request — and follow what happens to it. Kept and triaged by the console; you are mailed when it ships, or when triage makes it later than you expect."`

	// --- Testing ---
	Test   testcmd.Cmd   `cmd:"" help:"Run the generated e2e suite against a throwaway stack of its own: brings the project's compose up (unique project name, dynamic host ports), syncs the stores, runs the suite as an external HTTP/MCP client, then removes it (--keep leaves it running)."`
	Stress stresscmd.Cmd `cmd:"" help:"Load-test a deployed gateway with the generated stress presets. 'stress <target>' — hammers the URL under each preset's stress.yaml plan (concurrency/duration/thresholds), prints a throughput/latency report, and fails on a breached threshold (a CI load gate). Owns no stack; one run per invocation."`

	// --- Local stack (docker compose) ---
	// Project-management verbs (formerly the generated manage.sh).
	// Compose verbs shell out to `docker compose` in the project root.
	// `project` keeps the dev-machine-local registry (unique host-port
	// assignments + run presets) that `stack up` drives through.
	Project projectcmd.Cmd    `cmd:"" help:"Local project registry — list / import / remove / ports / ps + run presets. Keeps unique host ports across all installed projects (no env-file juggling) in ~/.w17/config.yaml. See 'project --help'."`
	Stack   stackcmd.Cmd      `cmd:"" help:"Local docker-compose lifecycle — build / up / down / logs / ps / restart. See 'stack --help'."`
	Db      dbcmd.Cmd         `cmd:"" help:"Local dev DB — manual snapshots scoped to the current initiative (save / list / activate / delete). See 'db snapshot --help'."`
	Ui      uicmd.Cmd         `cmd:"" help:"Serve the local web app — a human-facing view + controller over the project registry, presets, and local Docker stacks (the GUI counterpart to project/stack). On-demand, 127.0.0.1 only."`
	Clean   stackcmd.CleanCmd `cmd:"" help:"Remove codegen output (pb stubs / FE clients / languages / generated bundle files) while preserving hand-written packages."`
}

// explainsNothingHere reports whether the credential explanation would be
// noise for the command that just failed.
//
// The list is the commands that ESTABLISH a credential. For them an
// Unauthenticated means the email, the password or the account — never "you
// have no token", which is the state they exist to leave.
func explainsNothingHere(ctx *kong.Context) bool {
	switch strings.Fields(ctx.Command())[0] {
	case "login", "logout":
		return true
	default:
		return false
	}
}

// exitFn is the process-exit hook kong calls. Production uses the os.Exit
// default; tests override it to drive Run without killing the test runner.
var exitFn = os.Exit

// Run parses args against the command tree, runs the per-command lock-integrity
// guard, and dispatches. It is the single entrypoint main() calls.
func Run(args []string) {
	// codegen checks for updates first, through the update command — which
	// reaches the plugin commands, which import codegen; so the link is made
	// here, where every command is already in scope.
	codegencmd.PreGenerate = updatecmd.PreGenerate
	parser := kong.Must(&root,
		kong.Name("w17ctl"),
		kong.Description("w17 platform developer CLI — codegen, migrations, scaffolding, secrets, and the local stack. Drill into a section with `w17ctl <command> --help`."),
		// Top-level help lists only the section commands (init, plugin,
		// migrate, …) with their one-line help; it does not expand into
		// each section's subcommands. Drill in per section, e.g.
		// `w17ctl plugin --help`.
		kong.ConfigureHelp(kong.HelpOptions{NoExpandSubcommands: true}),
		kong.UsageOnError(),
		kong.Exit(exitFn),
	)
	ctx, err := parser.Parse(args)
	if err != nil {
		parser.FatalIfErrorf(err)
		return
	}
	// Per-command integrity guard: when the cwd is inside a w17 project, the
	// lock is the CLI-managed, ed25519-signed state manifest — verify it
	// before running ANY command so a hand-edited / tampered lock is refused
	// up front, not silently degraded (the LoadLockBestEffort paths swallow
	// the verify error). A fresh tree with no lock (pre-init) is fine: the
	// guard no-ops. Signature failures FatalIfErrorf with the
	// "regenerate via the CLI; do not hand-edit" message lock.Load returns.
	if err := verifyProjectLock(); err != nil {
		ctx.FatalIfErrorf(err)
		return
	}
	warnDeprecated(ctx)
	if err := ctx.Run(); err != nil {
		// ONE place, because the refusals this explains come from every command
		// that talks to a console, and a per-command hint is one somebody
		// forgets. It adds only what the CLIENT can see — which credential it
		// attached, which organization it named — and stays silent when the
		// server's own wording is already the whole story.
		//
		// Except for the commands that MAKE a credential rather than use one.
		// Every line of that explanation is about a credential that is missing,
		// stale, or bound to the wrong console — and `login` is what a reader
		// runs to fix all three. Printed under a failed `login` it answers a
		// question nobody asked and hides the one they did: a colleague being
		// onboarded was told "no stored credential for this console" and
		// "interactive: w17ctl login …" by the login they had just run.
		if explainsNothingHere(ctx) {
			ctx.FatalIfErrorf(err)
			return
		}
		ctx.FatalIfErrorf(core.ExplainAuthFailure(consoleAddrForDiagnostics(), err))
		return
	}
}

// verifyProjectLock sanity-checks the project lock when the cwd is inside a
// w17 project that has one — a present-but-malformed lock is refused up front
// rather than failing deep in a command. Returns nil when not in a project
// (FindProjectRoot fails) or no lock exists yet (a fresh / pre-init tree).
//
// This is a structural parse check only (the client does ZERO crypto — the
// authoritative ed25519 signature check is the console-side VerifyLock RPC the
// `w17ctl verify` command runs). The lock is read as opaque local config via
// the offline lockfile reader, never the private srcgo lock types.
func verifyProjectLock() error {
	root, err := core.FindProjectRoot()
	if err != nil {
		return nil // not inside a w17 project — nothing to verify
	}
	path := filepath.Join(root, lockfile.DefaultPath)
	if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) {
		return nil // fresh project, lock not written yet
	}
	if _, loadErr := lockfile.Load(path); loadErr != nil {
		return loadErr // present but corrupt / unparseable → refuse
	}
	return nil
}

// consoleAddrForDiagnostics is the console an error message should name: the
// one that was DIALED, falling back to resolution only when nothing was.
//
// Re-resolving is what this replaced, and it was wrong in a way the reader
// acts on: the handler passed an empty flag value, so resolution saw neither
// the command's --console nor its W17_CONSOLE_ADDR and fell through to the
// COMPILED default. Every auth failure then named that default whichever
// console had really been contacted — and the message tells the reader to set
// W17_CONSOLE_ADDR to it, which would bind their token to the wrong console
// and have it refused by the check meant to protect them.
//
// Its own function so the choice is testable: the handler around it runs
// inside kong's dispatch and a test that reached it would be testing kong.
func consoleAddrForDiagnostics() string {
	if addr := core.LastConsoleAddr(); addr != "" {
		return addr
	}
	addr, _ := core.ResolveConsoleAddr("")
	return addr
}
