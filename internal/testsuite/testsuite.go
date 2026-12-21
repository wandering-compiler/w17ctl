package testsuite

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/mod/modfile"
	"gopkg.in/yaml.v3"

	"github.com/wandering-compiler/w17ctl/internal/codegen"
	"github.com/wandering-compiler/w17ctl/internal/core"
	"github.com/wandering-compiler/w17ctl/internal/localtarget"
	"github.com/wandering-compiler/sdk/go/tooling/migrate/factory"
	// The SQLite migrator registers itself; w17ctl migrates whatever the project declares, SQLite included.
	_ "github.com/wandering-compiler/sdk/go/tooling/migrate/sqlitedriver"
)

// Config drives a run of the project's generated e2e suite against an
// EPHEMERAL, self-owned stack via [Config.Run]. It brings the project's
// OWN compose.yaml up — the
// real app launcher the developer maintains (their business layer, in
// any language, lives there; w17ctl never needs to know how to run it)
// — overriding only two things: a unique project name (so runs never
// collide) and the published host ports (remapped to dynamic so they
// never clash with a dev stack or a parallel run). It then discovers the
// gateway's assigned host port, builds the e2erunner as a host binary
// (cross-compiled in Docker — no local Go needed), runs it against
// http://localhost:<port> as a TRUE external client over the exposed
// port (no docker-internal networking), and tears the stack down.
type Config struct {
	// SyncFn reconciles the stack's stores to the project's protos, through
	// the console. Supplied by the command layer: the reconcile is a
	// command's job, and this package cannot import one without a cycle.
	//
	// Nil = no reconcile, which is the unit tests' shape and the shape of a
	// caller that manages its own schema.
	SyncFn func(root string, targets []factory.TargetSpec) error

	ComposeFile    string
	Project        string
	GatewayService string
	GatewayPort    int
	Format         string
	Mcp            string
	// RPC is the gateway's RPC listener, host:port (default: discovered).
	RPC         string
	Admin       string
	Domain      string
	Transport   string
	Verbose     bool
	Image       string
	GomodVolume string
	Keep        bool
	// KeepGoing / MaxFailures: a failed step ends only its own test, and the
	// suite reports every failure (the runner's -keep-going / -max-failures,
	// set through E2E_KEEP_GOING / E2E_MAX_FAILURES).
	KeepGoing   bool
	MaxFailures int
	Timeout     int
	Console     string

	// suiteEnv is what the suite's environment gains for this run: the
	// public origins device proofs name (dpop.go), when the stack declares
	// them.
	suiteEnv []string

	// probe re-asks the running stack where a discovered endpoint is now
	// (restart.go). Nil when there is no stack to ask.
	probe endpointProbe
}

// Seams over the exec primitives so every docker-driving helper (and the
// Run lifecycle that orchestrates them) is testable without invoking
// docker. The defaults below are the genuinely-un-mockable real-exec
// leaves — they are exercised in production and intentionally left
// uncovered by unit tests (see the package tests' leaf documentation).
var (
	lookPath  = exec.LookPath
	runCmd    = func(cmd *exec.Cmd) error { return cmd.Run() }
	outputCmd = func(cmd *exec.Cmd) ([]byte, error) { return withStderr(cmd.Output()) }
)

// withStderr folds a failed command's STDERR into its error.
//
// `cmd.Output()` already captures stderr — into ExitError.Stderr, which
// nothing read. So a compose failure reached the operator as
// `docker compose config: exit status 1` while the sentence explaining it
// ("services.core-server conflicts with imported resource") sat in the error
// value, discarded. A CI round went into re-running `docker compose config` by
// hand as a separate step to read a message this process had already been
// handed.
//
// Trimmed and bounded: compose can emit a lot, and an error is read in a
// terminal. The head is where the cause is — later lines are usually the same
// failure restated per file.
func withStderr(out []byte, err error) ([]byte, error) {
	var ee *exec.ExitError
	if !errors.As(err, &ee) || len(ee.Stderr) == 0 {
		return out, err
	}
	msg := strings.TrimSpace(string(ee.Stderr))
	const max = 2000
	if len(msg) > max {
		msg = msg[:max] + "\n  … (stderr truncated)"
	}
	return out, fmt.Errorf("%w\n%s", err, msg)
}

// Run owns the full lifecycle: build → wait → run → cleanup → done.
func (c *Config) Run() (err error) {
	root, err := core.FindProjectRoot()
	if err != nil {
		return err
	}
	view, err := core.DescribeLockFromRoot(c.Console, root)
	if err != nil {
		return err
	}
	if view.GetE2EDir() == "" {
		return fmt.Errorf("e2e is not enabled for this project (w17/lock.yaml generated_code.e2e_dir is unset)")
	}
	runnerDir := filepath.Join(root, filepath.FromSlash(view.GetServicesDir()), "e2erunner")
	if _, err := os.Stat(filepath.Join(runnerDir, "main_test.go")); err != nil {
		return fmt.Errorf("no generated e2erunner module at %s — run the project's codegen first", runnerDir)
	}
	if _, err := lookPath("docker"); err != nil {
		return fmt.Errorf("w17ctl test runs the stack in Docker; `docker` was not found on PATH")
	}

	composeFile, err := c.resolveComposeFile(root)
	if err != nil {
		return err
	}
	gatewaySvc, err := c.resolveGatewayService(composeFile, root)
	if err != nil {
		return err
	}
	project := c.Project
	if project == "" {
		project = composeBaseName(composeFile, root) + "-e2e-" + randToken()
	}

	// A CI checkout has no `.secrets` (gitignored): W17_E2E_SECRETS_<SVC>
	// supplies it for this run (secrets_env.go), removed again when it ends.
	seeded, err := seedSecretsFromEnv(filepath.Join(root, filepath.FromSlash(view.GetServicesDir())), os.Getenv)
	if err != nil {
		return err
	}
	defer removeAll(seeded)
	for _, p := range seeded {
		c.status("secrets", "wrote "+p+" from the environment for this run", nil)
	}

	// Inspect the merged config: remap published ports → dynamic (a
	// separate overlay; compose.yaml is untouched) + learn whether any
	// service needs a build step.
	override, hasBuild, err := c.analyzeCompose(composeFile, root)
	if err != nil {
		return err
	}
	files := []string{composeFile}
	if override != "" {
		files = append(files, override)
		defer func() { _ = os.Remove(override) }()
	}

	// A surface that binds devices: its proofs name the configured public
	// origins, not the ports this run published (dpop.go). Resolved before
	// anything is built or started, so an origin the suite cannot sign for
	// costs no build and no boot.
	adminSvc := resolveAdminService(files, project, root)
	rest, adminO, err := c.deviceOrigins(files, root, runnerDir, gatewaySvc, adminSvc)
	if err != nil {
		return err
	}
	restOrigin, adminOrigin := rest.value, adminO.value
	c.suiteEnv = dpopEnv(restOrigin, adminOrigin)

	// The other domains' surfaces, served by binaries other than the
	// gateway and admin above (endpoints.go) — their origins checked here
	// for the same reason.
	surfaces := runnerAccepts(stackSurfaces(files, root, gatewaySvc, adminSvc, c.GatewayPort), runnerDir)
	if err = checkSurfaceOrigins(surfaces, runnerSurfaces(runnerDir)); err != nil {
		return err
	}

	_ = runCmd(exec.Command("docker", "volume", "create", c.GomodVolume))

	// `done` is the last thing emitted, carrying the overall outcome.
	defer func() { c.status("done", "finished", map[string]any{"ok": err == nil}) }()

	// Cleanup is registered HERE, before the build, not after `up`.
	//
	// The stack starts owning docker state the moment `compose build`
	// starts — a build that fails on the fourth service still leaves the
	// images of the three that succeeded, under this run's unique project
	// name, and nothing will ever ask for that name again. Registered
	// after `up` (where it used to be), every return between the two —
	// a failed build, an unwritable bin/ dir, a failed e2erunner
	// cross-compile — skipped cleanup entirely and leaked whatever the
	// build had reached.
	//
	// `down` on a project that never came up is a no-op for the
	// containers and networks, so covering the wider span costs nothing;
	// what it adds is that EVERY non-signalled exit from here down runs
	// the teardown. `--keep` stays the one deliberate exception.
	if !c.Keep {
		defer func() {
			c.status("cleanup", "tearing down", map[string]any{"project": project})
			c.teardown(files, project, root)
		}()
	}

	// --- build: compose images (only when a service declares build:) +
	//     the suite host binary ----------------------------------------------
	c.status("build", "building the project + suite", map[string]any{"project": project})
	if hasBuild {
		if err = c.compose(files, project, root, "build"); err != nil {
			return fmt.Errorf("docker compose build: %w", err)
		}
	}
	bin := filepath.Join(root, "bin", "e2erunner")
	if err = os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		return err
	}
	if err = c.buildRunner(root, runnerDir, bin); err != nil {
		return fmt.Errorf("build e2erunner: %w", err)
	}

	// --- waiting: bring the stack up + block until every service HEALTHY --
	// `--wait` + per-service healthchecks mean the stack is genuinely
	// ready when this returns — the suite runs exactly once, never against
	// a half-up backend.
	c.status("waiting", fmt.Sprintf("bringing up %s (project %q) — waiting for healthy", filepath.Base(composeFile), project),
		map[string]any{"project": project, "compose": filepath.Base(composeFile)})
	// The stores FIRST, and their schema before anything that reads it.
	//
	// A generated stack used to carry its own schema step — a compose service
	// running `<binary> schema apply` over a rendered file, gated ahead of the
	// bundles by `depends_on: service_completed_successfully`. The file is
	// gone: a store's schema is the difference between what it HOLDS and what
	// the protos say, and the console computes that. So the step runs from
	// here, where both the console and the (dynamically published) stores are
	// reachable — and it still has to happen before the bundles start, because
	// a bundle whose tables do not exist never becomes healthy.
	if err = c.syncStores(files, composeFile, project, root); err != nil {
		return err
	}

	upArgs := []string{"up", "-d", "--wait"}
	if c.Timeout > 0 {
		upArgs = append(upArgs, "--wait-timeout", fmt.Sprint(c.Timeout))
	}
	if err = c.compose(files, project, root, upArgs...); err != nil {
		// No explicit teardown: the defer above already covers this
		// return, and a half-up stack is exactly what it exists for.
		return fmt.Errorf("docker compose up: %w (the stack did not become healthy)%s", err, c.notReadyLogs(files, project, root))
	}
	if c.Keep {
		defer c.status("keep", fmt.Sprintf("stack left running as project %q (tear down: docker compose -p %s down -v)", project, project), map[string]any{"project": project})
	}

	port, err := c.servicePort(files, project, root, gatewaySvc, c.GatewayPort)
	if err != nil {
		return err
	}
	target := fmt.Sprintf("http://localhost:%d", port)
	discovered := map[string]discoveredEndpoint{"gateway": {svc: gatewaySvc, containerPort: c.GatewayPort}}

	// Auto-discover the gateway's MCP listener (same service, its own
	// published container port) so MCP scenarios run without a manual
	// --mcp — the counterpart to discovering the REST port above. A
	// project with no gateway-native MCP surface publishes no such port,
	// so discovery fails and MCP stays off (its scenarios skip cleanly).
	// An explicit --mcp always wins.
	mcp := c.Mcp
	if mcp == "" {
		if mp, perr := c.servicePort(files, project, root, gatewaySvc, mcpContainerPort); perr == nil {
			mcp = fmt.Sprintf("http://localhost:%d%s", mp, mcpEndpointPath)
			discovered["mcp"] = discoveredEndpoint{svc: gatewaySvc, containerPort: mcpContainerPort, path: mcpEndpointPath}
		}
	}

	// The gateway's RPC listener, the same way: a project with no
	// (w17.rpc_api) publishes no :8082, and its RPC scenarios (none) stay
	// off. An explicit --rpc always wins.
	rpc := c.RPC
	if rpc == "" {
		if rp, perr := c.servicePort(files, project, root, gatewaySvc, rpcContainerPort); perr == nil {
			rpc = fmt.Sprintf("%slocalhost:%d", rpcScheme, rp)
			discovered["rpc"] = discoveredEndpoint{svc: gatewaySvc, containerPort: rpcContainerPort, rpc: true}
		}
	} else if !strings.HasPrefix(rpc, rpcScheme) {
		rpc = rpcScheme + rpc
	}

	// Auto-discover the admin's listener — see discoverAdmin for the two
	// topologies it has to cover. A project with no admin surface resolves
	// nothing, leaving the admin scenarios to skip cleanly. An explicit
	// --admin always wins.
	admin := c.Admin
	if admin == "" {
		var adminAt discoveredEndpoint
		admin, adminAt = c.discoverAdmin(files, project, root, gatewaySvc)
		if admin != "" {
			discovered["admin"] = adminAt
		}
	}
	// The other domains' surfaces (endpoints.go), discovered like the
	// gateway's so a restarted container is followed to its new port too.
	domains := c.resolveEndpoints(files, project, root, surfaces)
	for _, d := range domains {
		path := ""
		if d.surface == "mcp" {
			path = mcpEndpointPath
		}
		discovered[d.name] = discoveredEndpoint{svc: d.svc, containerPort: d.port, path: path, rpc: d.surface == "rpc"}
	}
	probe := &composeProbe{c: c, files: files, project: project, root: root, endpoints: discovered}
	probe.remember()
	c.probe = probe

	// A transport the caller ASKED for and that has no endpoint would run
	// zero scenarios — the suite itself now fails on that rather than
	// reporting a green run of nothing, but failing here is better still:
	// it happens before the suite is driven, and it can name the discovery
	// that came up empty, which the suite cannot.
	if err = requireRPCScenarios(c.Transport, runnerDir); err != nil {
		return err
	}
	// A transport another domain's service serves counts too: in a project
	// of several domains the RPC (or MCP, or admin) surface may be one
	// domain's only, and its scenarios are dialled there.
	if err = c.requireRequestedTransport(orDomainSurface(mcp, domains, "mcp"),
		orDomainSurface(admin, domains, "admin"), orDomainSurface(rpc, domains, "rpc")); err != nil {
		return err
	}

	// An endpoint that never starts accepting is a STACK failure, and it
	// has to be reported as one. `up --wait` returning Healthy and a
	// published port answering are two different readinesses, and nothing
	// orders them: discovery can hand back a port whose listener is not
	// accepting yet. Driving the suite anyway produced the most misleading
	// output this tool emits — every check failing at step 1 with
	// `connection refused`, under a `FAIL`, an exit 1 and a list of `✗`,
	// while the same log said `Healthy` a few lines above. It reads as
	// "I broke the suite", and it costs whoever sees it a search through
	// their own diff.
	//
	// So: wait here, and if it never comes up, fail with a sentence that
	// says the stack is the problem. Same slot and same reasoning as
	// requireRequestedTransport above — before the suite is driven, and
	// naming what the suite itself cannot see.
	endpoints := map[string]string{"gateway": target, "mcp": mcp, "admin": admin, "rpc": rpc}
	for _, d := range domains {
		endpoints[d.name] = d.url
	}
	if err = c.awaitReachable(endpoints); err != nil {
		return err
	}
	// awaitReachable follows an endpoint whose container restarted to its new
	// port, so the suite is driven at where the stack IS, not where it was.
	target, mcp, admin, rpc = endpoints["gateway"], endpoints["mcp"], endpoints["admin"], endpoints["rpc"]
	// The other domains' surfaces, at where they are now, for the runner.
	entries, domainURLs := endpointEntries(domains, endpoints)
	c.suiteEnv = append(c.suiteEnv, endpointsEnvVar(entries)...)

	// --- running: drive the suite as an external client over the port -----
	running := map[string]any{"target": target, "gateway": gatewaySvc, "mcp": mcp, "admin": admin}
	if restOrigin != "" {
		running["dpop_origin"] = restOrigin
	}
	if adminOrigin != "" {
		running["admin_dpop_origin"] = adminOrigin
	}
	if len(entries) > 0 {
		running["endpoints"] = entries
	}
	msg := fmt.Sprintf("gateway %s → %s", gatewaySvc, target)
	for _, name := range slices.Sorted(maps.Keys(domainURLs)) {
		msg += fmt.Sprintf(", %s → %s", name, domainURLs[name])
	}
	c.status("running", msg+" — running the suite", running)
	if rpc != "" {
		// An environment variable, not -rpc: a runner generated before it
		// knew the RPC surface still starts.
		c.suiteEnv = append(c.suiteEnv, e2eVar("E2E_RPC", rpcAddress(rpc))...)
	}
	// The CLI scenarios run the bundle's binary in a one-off container of
	// this run's stack (cli.go).
	cliEnv := cliConfig(runnerDir, files, project, root)
	if err = requireCLI(c.Transport, cliEnv); err != nil {
		return err
	}
	c.suiteEnv = append(c.suiteEnv, cliEnv...)
	err = c.runSuite(bin, target, mcp, admin)
	if err != nil {
		// A suite that failed because the stack moved under it must say so:
		// a list of ✗ alone reads as broken tests.
		if note := stackChangedDuringRun(c.probe, endpoints); note != "" {
			err = fmt.Errorf("%w\n\n%s", err, note)
		}
	}
	return err
}

// status reports a lifecycle phase. text → a human line on stderr; json →
// an NDJSON `{type:status,phase,message,…}` record on stdout (the machine
// channel), carrying any structured extras.
func (c *Config) status(phase, message string, extra map[string]any) {
	if c.Format == "json" {
		rec := map[string]any{"type": "status", "phase": phase, "message": message}
		for k, v := range extra {
			rec[k] = v
		}
		b, _ := json.Marshal(rec)
		fmt.Fprintln(os.Stdout, string(b))
		return
	}
	fmt.Fprintf(os.Stderr, "w17ctl test: %s\n", message)
}

// resolveComposeFile picks the project's launcher compose file.
func (c *Config) resolveComposeFile(root string) (string, error) {
	if c.ComposeFile != "" {
		p := c.ComposeFile
		if !filepath.IsAbs(p) {
			p = filepath.Join(root, p)
		}
		if _, err := os.Stat(p); err != nil {
			return "", fmt.Errorf("compose file %s: %w", p, err)
		}
		return p, nil
	}
	for _, name := range []string{"compose.yaml", "compose.yml", "docker-compose.yml", "docker-compose.yaml"} {
		p := filepath.Join(root, name)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("no compose file at %s (expected compose.yaml)", root)
}

// discoverAdmin resolves the admin console's base URL from the running
// stack, covering BOTH topologies the admin ships in:
//
//   - SPLIT — the admin is its own compose service (name ending in
//     `-admin`) serving on adminContainerPort.
//   - COMPOSED — the admin is absorbed into the composed binary, so there
//     is no `-admin` service at all: it keeps its own listener inside the
//     gateway's process, on composedAdminContainerPort (port per surface).
//
// Only the split shape was ever looked for, so on a composed stack every
// admin scenario skipped and the run still reported PASS. Returns "" when
// neither resolves — a project with no admin surface, which is most of
// them.
func (c *Config) discoverAdmin(files []string, project, root, gatewaySvc string) (string, discoveredEndpoint) {
	if svc := resolveAdminService(files, project, root); svc != "" {
		if ap, err := c.servicePort(files, project, root, svc, adminContainerPort); err == nil {
			return fmt.Sprintf("http://localhost:%d", ap), discoveredEndpoint{svc: svc, containerPort: adminContainerPort}
		}
		return "", discoveredEndpoint{}
	}
	if gatewaySvc == "" {
		return "", discoveredEndpoint{}
	}
	if ap, err := c.servicePort(files, project, root, gatewaySvc, composedAdminContainerPort); err == nil {
		return fmt.Sprintf("http://localhost:%d", ap), discoveredEndpoint{svc: gatewaySvc, containerPort: composedAdminContainerPort}
	}
	return "", discoveredEndpoint{}
}

// requireRPCScenarios refuses --transport rpc for a runner with no RPC
// scenarios: one generated by an engine before the RPC surface (v0.1.x). It
// would otherwise run the other transports, pass, and have tested no RPC —
// the gateway still publishes the RPC listener, so the endpoint check below
// is satisfied.
func requireRPCScenarios(transport, runnerDir string) error {
	asked := false
	for _, t := range strings.Split(transport, ",") {
		if strings.TrimSpace(t) == "rpc" {
			asked = true
		}
	}
	if !asked {
		return nil
	}
	if _, err := os.Stat(filepath.Join(runnerDir, rpcScenariosFile)); err == nil {
		return nil
	}
	return fmt.Errorf("--transport=%s: this project's suite has no RPC scenarios — its codegen engine predates the RPC transport (`w17ctl codegen-version` moves the project to one that has it), or nothing it serves is exposed over RPC, or its RPC surface binds tokens to device keys (the RPC caller signs no DPoP proof yet, so codegen leaves those scenarios out and says so); leave rpc out of --transport", transport)
}

// orDomainSurface is url, or else the first of the other domains' surfaces
// of that kind, or "" when neither serves it.
func orDomainSurface(url string, domains []resolvedSurface, surface string) string {
	if url != "" {
		return url
	}
	for _, d := range domains {
		if d.surface == surface {
			return d.url
		}
	}
	return ""
}

// requireRequestedTransport refuses a --transport whose endpoint is not
// configured. Asking for one transport and getting a green run of zero
// scenarios is the worst outcome available here: it reads as "the admin
// suite passes" when the admin was never contacted.
//
// Only an EXPLICIT --transport is guarded here, before anything starts —
// each transport it lists. A full run over a project with no MCP or no admin
// surface is the normal case: it bakes no scenario of that transport, so
// there is nothing to run. A project that DOES bake them and whose endpoint
// was not found fails in the suite itself, which runSuite starts full
// (E2E_REQUIRE_ALL): each such scenario fails, naming its transport.
func (c *Config) requireRequestedTransport(mcp, admin, rpc string) error {
	for _, t := range strings.Split(c.Transport, ",") {
		switch strings.TrimSpace(t) {
		case "mcp":
			if mcp == "" {
				return fmt.Errorf("--transport=%s: no MCP endpoint — neither the gateway service nor another domain's service publishes :%d, "+
					"so every MCP scenario would skip and the run would pass without testing them; "+
					"pass --mcp http://localhost:<port> (or leave mcp out of --transport)", c.Transport, mcpContainerPort)
			}
		case "admin":
			if admin == "" {
				return fmt.Errorf("--transport=%s: no admin endpoint — found neither a `-admin` compose service on :%d "+
					"(split topology) nor an absorbed admin on the gateway service's :%d (composed binary), "+
					"so every admin scenario would skip and the run would pass without testing them; "+
					"pass --admin http://localhost:<port> (or leave admin out of --transport)",
					c.Transport, adminContainerPort, composedAdminContainerPort)
			}
		case "rpc":
			if rpc == "" {
				return fmt.Errorf("--transport=%s: no RPC endpoint — neither the gateway service nor another domain's service publishes :%d, "+
					"so every RPC scenario would skip and the run would pass without testing them; "+
					"pass --rpc localhost:<port> (or leave rpc out of --transport)", c.Transport, rpcContainerPort)
			}
		}
	}
	return nil
}

// resolveAdminService finds the admin bundle's compose service by the
// `-admin` suffix the admin generator names it with. Returns "" when the
// project has no admin surface — not an error, since most don't: a
// composed binary absorbs the admin and publishes it itself (see
// discoverAdmin).
func resolveAdminService(files []string, project, root string) string {
	if len(files) == 0 {
		return ""
	}
	svcs := resolvedComposeServices(files[0], root)
	if len(svcs) == 0 {
		svcs = composeServices(files[0])
	}
	for _, s := range svcs {
		if strings.HasSuffix(s, "-admin") {
			return s
		}
	}
	return ""
}

// resolveGatewayService finds the REST gateway's compose service: the
// flag, else the service whose name ends in -gateway.
//
// Discovery reads the FULLY MERGED service list (`docker compose config
// --services`), which resolves Compose `include:` — the canonical stack
// (`compose.w17.yaml`) pulls the app-tier bundles' `w17/services/*/
// compose.yaml` in via `include:`, so the `<domain>-gateway` service is
// not defined at the launcher file's top level. Falling back to a raw
// top-level `services:` scan would miss it and force an explicit
// --gateway-service. If the merge fails (e.g. docker absent under test),
// fall back to the raw parse.
func (c *Config) resolveGatewayService(composeFile, root string) (string, error) {
	if c.GatewayService != "" {
		return c.GatewayService, c.checkGatewayService(composeFile, root, c.GatewayService)
	}
	svcs := resolvedComposeServices(composeFile, root)
	if len(svcs) == 0 {
		svcs = composeServices(composeFile)
	}
	for _, s := range svcs {
		if strings.HasSuffix(s, "-gateway") {
			return s, nil
		}
	}
	for _, s := range svcs {
		if strings.Contains(s, "gateway") {
			return s, nil
		}
	}
	// Composed topology: the gateway is absorbed into a binary the author
	// named (`app-server`, …), so no service name carries the word at all.
	// What still holds is the SURFACE — that binary is the process
	// publishing the REST port — so ask the merged config who does. Only
	// when exactly one service does: two candidates is a stack this
	// heuristic has no business picking from.
	if pub := servicesPublishing(composeFile, root, c.GatewayPort); len(pub) == 1 {
		return pub[0], nil
	}
	return "", fmt.Errorf("could not find a gateway service in %s — no service is named `*-gateway` and none uniquely publishes :%d "+
		"(a composed binary serves REST itself); pass --gateway-service (services: %s)",
		filepath.Base(composeFile), c.GatewayPort, strings.Join(svcs, ", "))
}

// checkGatewayService vets an EXPLICIT --gateway-service against the
// merged config, before the stack is brought up.
//
// The flag is an override, so it is never second-guessed on what it picks
// — but a name the stack does not have (a typo, a bundle renamed by a
// regen) or one that serves no REST port cannot possibly work: port
// discovery fails minutes later, after a full build + up, with docker's
// "not running" for a service that was never going to run. Naming it here
// costs one already-cached compose parse and turns that into an
// instant, precise message that also lists the services that DO publish
// the port.
//
// Both checks stay silent when the merged config is unreadable (docker
// absent, an invalid compose): an unknown stack must not be reported as a
// bad flag.
func (c *Config) checkGatewayService(composeFile, root, svc string) error {
	svcs := resolvedComposeServices(composeFile, root)
	if len(svcs) == 0 {
		return nil
	}
	if !slices.Contains(svcs, svc) {
		return fmt.Errorf("--gateway-service %q is not a service in %s (services: %s)",
			svc, filepath.Base(composeFile), strings.Join(svcs, ", "))
	}
	// Only when the stack is KNOWN to serve the port elsewhere. "Nobody
	// publishes it" is the ambiguous case — an unreadable config looks the
	// same — and the port call downstream reports it either way.
	pub := servicesPublishing(composeFile, root, c.GatewayPort)
	if len(pub) > 0 && !slices.Contains(pub, svc) {
		return fmt.Errorf("--gateway-service %q publishes no :%d, so the suite has no gateway to drive "+
			"(services publishing :%d: %s) — name one of those, or pass --gateway-port for a gateway on another port",
			svc, c.GatewayPort, c.GatewayPort, strings.Join(pub, ", "))
	}
	return nil
}

// servicesPublishing lists the merged config's services that publish
// `port` as a container port, sorted so the answer never depends on map
// order. Returns nil on any error (docker missing / invalid config) — the
// caller treats "don't know" and "nobody" alike.
func servicesPublishing(composeFile, root string, port int) []string {
	out, err := outputCmd(exec.Command("docker", "compose", "-f", composeFile, "--project-directory", root, "config", "--format", "json"))
	if err != nil {
		return nil
	}
	var cfg struct {
		Services map[string]struct {
			Ports []struct {
				Target int `json:"target"`
			} `json:"ports"`
		} `json:"services"`
	}
	if json.Unmarshal(out, &cfg) != nil {
		return nil
	}
	var names []string
	for name, svc := range cfg.Services {
		for _, p := range svc.Ports {
			if p.Target == port {
				names = append(names, name)
				break
			}
		}
	}
	sort.Strings(names)
	return names
}

// reclaimLabelKey / workspace mirror the label the platform's own Go tests put
// on the OTHER family of ephemeral containers they start (detached
// databases). Both families have to answer to one sweep —
// `make docker-sweep`, which filters
// `--filter label=w17-test-workspace=$(W17_WORKSPACE)` — so the key and the
// value have to be identical on both sides.
//
// Duplicated rather than imported: w17ctl is the PUBLIC thin client and imports
// no private code. A gate where w17ctl is developed checks the two spellings
// against each other so the duplication cannot drift silently.
const reclaimLabelKey = "w17-test-workspace"

// workspace mirrors the Makefile's W17_WORKSPACE (which it exports) and falls
// back to the Makefile's own default. A bare `w17ctl test` outside make still
// labels its stack — an UNLABELLED container is the one thing this must never
// produce, because it is invisible to every sweep by construction.
func workspace() string {
	if w := strings.TrimSpace(os.Getenv("W17_WORKSPACE")); w != "" {
		return w
	}
	return "w17gen"
}

// analyzeCompose reads the merged compose config once and returns (a) a temp
// override applied on top of the project's own compose.yaml, and (b) whether
// any service has a `build:` directive (so the caller can skip
// `docker compose build` — and its "No services to build" warning — for an
// image-only stack). The developer's compose.yaml is never edited.
//
// The override carries TWO things:
//
//   - every published port remapped to a DYNAMIC host port (`ports: !override`
//     with the container port only → Docker assigns a free one, so parallel
//     runs never collide);
//   - the reclaim LABEL on every service.
//
// The label is why this is now emitted unconditionally, where it used to
// return "" for a stack that publishes no ports. `w17ctl test` tears its
// stack down in a `defer`, and a defer does not survive a signalled death —
// Ctrl-C, a CI timeout, an OOM kill. What is left then is a full compose
// stack (databases, brokers, gateways) that `make docker-sweep` cannot see,
// because the sweep collects by this label and nothing here applied it.
// That is not hypothetical: two such stacks, fifteen containers, were found
// alive 46 hours after the run that started them, seven still healthy, while
// the sweep reported "no leftovers".
//
// The label matches the one the Go-test container family has carried all
// along — same key, same workspace value, so one sweep collects both. It is
// spelled out rather than imported: w17ctl is the public thin client and
// imports no private code, so the agreement is pinned by a gate instead.
// storePort is the port a relational store listens on, recognised by the
// service's IMAGE.
//
// By image rather than by what the service publishes, because several stacks
// reset the publication on their database outright — nothing inside the
// compose network dials it — and a rule keyed on the published port then finds
// no store at all. The sync would do nothing, say nothing, and the bundles
// would start against empty tables.
func storePort(image string) int {
	// The image NAME is this function's own question; the port that name implies
	// is localtarget's one table (localtarget.EnginePort). Spelled here too, the
	// two would be free to disagree — and a wrong container port is silent in a
	// particular way: the lookup finds nothing, which reads as "no store at all".
	image = strings.ToLower(image)
	var dialect string
	switch {
	// postgis covers imresamu/postgis and the built w17-postgis-pgvector;
	// pgvector/pgvector names neither of the first two and is Postgres too.
	case strings.Contains(image, "postgres"), strings.Contains(image, "postgis"), strings.Contains(image, "pgvector"):
		dialect = "postgres"
	case strings.Contains(image, "mysql"), strings.Contains(image, "mariadb"):
		dialect = "mysql"
	default:
		return 0
	}
	port, _ := localtarget.EnginePort(dialect)
	return port
}

// TestHostPortsEnv narrows the dynamic host ports `w17ctl test` publishes to
// a range, `<low>-<high>` (e.g. 17100-17199): Docker then picks a free port
// IN it for every publication. For a machine where a workspace owns a port
// range and nothing outside it is reachable or its own. Unset = any free port.
const TestHostPortsEnv = "W17_TEST_HOST_PORTS"

// testHostPorts is the `<low>-<high>:` prefix of every published port the
// override writes, or "" when TestHostPortsEnv is unset.
func testHostPorts() (string, error) {
	v := strings.TrimSpace(os.Getenv(TestHostPortsEnv))
	if v == "" {
		return "", nil
	}
	lo, hi, ok := strings.Cut(v, "-")
	l, lerr := strconv.Atoi(lo)
	h, herr := strconv.Atoi(hi)
	if !ok || lerr != nil || herr != nil || l < 1 || h > 65535 || l > h {
		return "", fmt.Errorf("%s=%q: want a host port range <low>-<high>, e.g. 17100-17199", TestHostPortsEnv, v)
	}
	return fmt.Sprintf("%d-%d:", l, h), nil
}

func (c *Config) analyzeCompose(composeFile, root string) (override string, hasBuild bool, err error) {
	out, err := outputCmd(exec.Command("docker", "compose", "-f", composeFile, "--project-directory", root, "config", "--format", "json"))
	if err != nil {
		return "", false, fmt.Errorf("docker compose config: %w", err)
	}
	var cfg struct {
		Services map[string]struct {
			Build json.RawMessage `json:"build"`
			Image string          `json:"image"`
			Ports []struct {
				Target   int    `json:"target"`
				Protocol string `json:"protocol"`
			} `json:"ports"`
			Volumes []struct {
				Target string `json:"target"`
			} `json:"volumes"`
		} `json:"services"`
		Networks map[string]struct {
			Name     string `json:"name"`
			External any    `json:"external"`
		} `json:"networks"`
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		return "", false, fmt.Errorf("parse compose config: %w", err)
	}
	names := make([]string, 0, len(cfg.Services))
	for n := range cfg.Services {
		names = append(names, n)
	}
	sort.Strings(names)
	testEnv, err := testOverlayEnv(filepath.Join(root, TestOverlayFile))
	if err != nil {
		return "", false, err
	}

	hostPorts, err := testHostPorts()
	if err != nil {
		return "", false, err
	}
	pgTmpfs, err := postgresTmpfs(os.Getenv)
	if err != nil {
		return "", false, err
	}

	var b strings.Builder
	b.WriteString("# generated by w17ctl test — reclaim label + published ports → dynamic\nservices:\n")
	for _, n := range names {
		svc := cfg.Services[n]
		builds := len(svc.Build) > 0 && string(svc.Build) != "null"
		if builds {
			hasBuild = true
		}
		fmt.Fprintf(&b, "  %s:\n    labels:\n      %s: %q\n", n, reclaimLabelKey, workspace())
		// The same label on the IMAGE, for the services that build one.
		// The container label above makes a leaked stack sweepable; it
		// says nothing about the `<project>-<service>` image compose
		// built for it, and an image carries no trace of the containers
		// that once ran it. Teardown removes those images with
		// `--rmi local`, but teardown is a `defer` — a signalled death
		// skips it and leaves the images behind with the containers.
		// This is what makes that residue collectable by the same
		// workspace-scoped `make docker-sweep` as everything else.
		if builds {
			fmt.Fprintf(&b, "    build:\n      labels:\n        %s: %q\n", reclaimLabelKey, workspace())
		}
		if env := testEnv[n]; len(env) > 0 {
			keys := make([]string, 0, len(env))
			for k := range env {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			b.WriteString("    environment:\n")
			for _, k := range keys {
				// `$` doubled: compose interpolates this file too, and the
				// overlay's value is meant literally, as written there.
				fmt.Fprintf(&b, "      %s: %q\n", k, strings.ReplaceAll(env[k], "$", "$$"))
			}
		}
		// On CI the suite's Postgres keeps its data in memory: a run's
		// database lives as long as the run, and a disk-backed volume is the
		// slowest part of a CI machine. Mounted over the data volume's own
		// target (compose merges volumes by target), so init scripts stay.
		if pgTmpfs != "" {
			for _, v := range svc.Volumes {
				if strings.HasPrefix(v.Target, "/var/lib/postgresql") {
					fmt.Fprintf(&b, "    volumes:\n      - type: tmpfs\n        target: %s\n        tmpfs:\n          size: %s\n", v.Target, pgTmpfs)
					break
				}
			}
		}
		if len(svc.Ports) == 0 {
			// A store that publishes nothing still has to be reachable from
			// here: the schema sync runs on THIS side and dials it by host
			// port. Published dynamically like everything else, so it cannot
			// collide with a parallel run.
			if port := storePort(svc.Image); port != 0 {
				fmt.Fprintf(&b, "    ports: !override\n      - \"%s%d\"\n", hostPorts, port)
			}
			continue
		}
		fmt.Fprintf(&b, "    ports: !override\n")
		for _, p := range svc.Ports {
			proto := ""
			if p.Protocol != "" && p.Protocol != "tcp" {
				proto = "/" + p.Protocol
			}
			fmt.Fprintf(&b, "      - \"%s%d%s\"\n", hostPorts, p.Target, proto)
		}
	}
	// The reclaim label on the stack's own NETWORKS too. A signalled run
	// leaves its `<project>_default` bridge behind with its containers, and
	// once `make docker-sweep` has removed those containers nothing ties the
	// network to the run any more — the sweep removed 35 runs' containers on
	// the shared host and left all 35 bridges, each holding a /24 of the
	// daemon's address pool. Labelled, a sweep can still find an EMPTY one.
	//
	// Only networks this project OWNS: an external network belongs to
	// someone else, and one whose name is not `<project>_<key>` was named
	// explicitly — possibly to be shared — so it is not this run's to mark.
	if len(names) > 0 {
		nets := make([]string, 0, len(cfg.Networks))
		for k, n := range cfg.Networks {
			if ext, _ := n.External.(bool); ext {
				continue
			}
			if !strings.HasSuffix(n.Name, "_"+k) {
				continue
			}
			nets = append(nets, k)
		}
		sort.Strings(nets)
		if len(nets) > 0 {
			b.WriteString("networks:\n")
			for _, k := range nets {
				fmt.Fprintf(&b, "  %s:\n    labels:\n      %s: %q\n", k, reclaimLabelKey, workspace())
			}
		}
	}
	if len(names) == 0 {
		return "", hasBuild, nil
	}
	f := filepath.Join(os.TempDir(), "w17ctl-ports-"+randToken()+".yaml")
	if err := os.WriteFile(f, []byte(b.String()), 0o644); err != nil {
		return "", hasBuild, err
	}
	return f, hasBuild, nil
}

// TestOverlayFile is the test-stack configuration codegen writes beside
// compose.yaml: per service, the environment the suite's stack runs with
// (today, the gateways' rate limit off — a suite registers many accounts from
// one address).
const TestOverlayFile = "compose.test.yaml"

// testOverlayEnv reads TestOverlayFile's `services.<name>.environment`. Its
// entries go into the run's own override, and only for the services the stack
// has: layered as a compose file of its own, an entry for a service the
// project's compose.yaml does not declare would be a service with no image,
// and compose refuses the whole stack. A missing file is no overlay.
func testOverlayEnv(path string) (map[string]map[string]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var doc struct {
		Services map[string]struct {
			Environment yaml.Node `yaml:"environment"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
	}
	out := make(map[string]map[string]string, len(doc.Services))
	for name, svc := range doc.Services {
		env, err := composeEnvironment(&svc.Environment)
		if err != nil {
			return nil, fmt.Errorf("%s: services.%s.environment: %w", filepath.Base(path), name, err)
		}
		out[name] = env
	}
	return out, nil
}

// composeEnvironment reads an `environment:` in either form compose takes:
// a map (`KEY: value`) or a list (`- KEY=value`). A key with no value (`KEY:`
// or a bare `- KEY`) has nothing here to pass on and is skipped in both forms:
// written into the override as an empty string, it would blank the value the
// project's own compose file sets.
func composeEnvironment(n *yaml.Node) (map[string]string, error) {
	switch n.Kind {
	case 0:
		return nil, nil
	case yaml.MappingNode:
		var raw map[string]*string
		if err := n.Decode(&raw); err != nil {
			return nil, err
		}
		m := make(map[string]string, len(raw))
		for k, v := range raw {
			if v != nil {
				m[k] = *v
			}
		}
		return m, nil
	case yaml.SequenceNode:
		var list []string
		if err := n.Decode(&list); err != nil {
			return nil, err
		}
		m := make(map[string]string, len(list))
		for _, kv := range list {
			if k, v, ok := strings.Cut(kv, "="); ok {
				m[k] = v
			}
		}
		return m, nil
	}
	return nil, fmt.Errorf("want a map or a list")
}

// syncStores brings the stack's relational stores up on their own and
// reconciles each one to the project's protos.
//
// A stack with no relational store does nothing here — the schemaless ones are
// provisioned by the bundle that owns them, not diffed.
//
// SyncFn is supplied by the caller (cmd/test), because the reconcile is a
// command's job and this package cannot import one without an import cycle.
// Nil = the caller did not ask for it, which is what the unit tests use.
func (c *Config) syncStores(files []string, composeFile, project, root string) error {
	if c.SyncFn == nil {
		return nil
	}
	stores, err := c.storeServices(composeFile, root)
	if err != nil {
		return err
	}
	if len(stores) == 0 {
		return nil
	}
	names := make([]string, 0, len(stores))
	for n := range stores {
		names = append(names, n)
	}
	sort.Strings(names)

	c.status("schema", fmt.Sprintf("bringing up %d store(s) and reconciling their schema", len(names)),
		map[string]any{"stores": names})
	upArgs := append([]string{"up", "-d", "--wait", "--wait-timeout", "180"}, names...)
	if err := c.compose(files, project, root, upArgs...); err != nil {
		return fmt.Errorf("docker compose up (stores): %w", err)
	}

	targets := make([]factory.TargetSpec, 0, len(names))
	for _, name := range names {
		port, err := c.servicePort(files, project, root, name, stores[name])
		if err != nil {
			return fmt.Errorf("store %s: %w", name, err)
		}
		dsn := localtarget.DSN(storeDialect(stores[name]), codegen.ConnectionDomain(name), port)
		if dsn == "" {
			continue
		}
		targets = append(targets, factory.TargetSpec{Connection: name, DSN: dsn})
	}
	if len(targets) == 0 {
		return nil
	}
	if err := c.SyncFn(root, targets); err != nil {
		return fmt.Errorf("schema sync: %w", err)
	}
	return nil
}

// storeDialect names the dialect a container port belongs to — the inverse of
// the same one table, not a second copy of it.
func storeDialect(containerPort int) string {
	dialect, ok := localtarget.DialectByEnginePort(containerPort)
	if !ok {
		return ""
	}
	// Redis has an engine port but no schema to reconcile, so the suite's store
	// sync has nothing to do with it.
	if dialect == "redis" {
		return ""
	}
	return dialect
}

// storeServices lists the stack's relational stores as service → container
// port, discovered from the resolved config so it needs no list and survives a
// stack growing one.
func (c *Config) storeServices(composeFile, root string) (map[string]int, error) {
	out, err := outputCmd(exec.Command("docker", "compose", "-f", composeFile, "--project-directory", root, "config", "--format", "json"))
	if err != nil {
		return nil, fmt.Errorf("docker compose config: %w", err)
	}
	var cfg struct {
		Services map[string]struct {
			Image string `json:"image"`
		} `json:"services"`
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		return nil, fmt.Errorf("parse compose config: %w", err)
	}
	found := map[string]int{}
	for name, svc := range cfg.Services {
		if port := storePort(svc.Image); port != 0 {
			found[name] = port
		}
	}
	return found, nil
}

// compose runs a `docker compose` subcommand (with every -f file)
// streamed to the user.
func (c *Config) compose(files []string, project, root string, args ...string) error {
	full := []string{"compose"}
	for _, f := range files {
		full = append(full, "-f", f)
	}
	full = append(full, "-p", project, "--project-directory", root)
	full = append(full, args...)
	cmd := exec.Command("docker", full...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	return runCmd(cmd)
}

// notReadyLogTail is how many log lines of each service that did not come
// up the failure carries.
const notReadyLogTail = 20

// notReadyLogs is the tail of the log of each service of a stack that did
// not come up, for the error that says so. The cause is usually one line
// there — a required setting the test stack does not load, a bundle whose
// table does not exist — and "check the service logs" sent the reader to
// find which service, then to read its log, for that line. Best effort: a
// failing `ps` or `logs` leaves the hint it replaced.
func (c *Config) notReadyLogs(files []string, project, root string) string {
	base := []string{"compose"}
	for _, f := range files {
		base = append(base, "-f", f)
	}
	base = append(base, "-p", project, "--project-directory", root)
	ps, err := outputCmd(exec.Command("docker", append(append([]string{}, base...), "ps", "-a", "--format", "json")...))
	if err != nil {
		return " — check the service logs"
	}
	svcs := notReadyServices(ps)
	if len(svcs) == 0 {
		return " — check the service logs"
	}
	var b strings.Builder
	for _, svc := range svcs {
		logs, err := outputCmd(exec.Command("docker", append(append([]string{}, base...), "logs", "--no-color", "--no-log-prefix", "--tail", fmt.Sprint(notReadyLogTail), svc.name)...))
		fmt.Fprintf(&b, "\n\n%s is %s; the last %d lines of its log:\n", svc.name, svc.state, notReadyLogTail)
		if err != nil {
			fmt.Fprintf(&b, "  (docker compose logs %s: %v)", svc.name, err)
			continue
		}
		for _, line := range strings.Split(strings.TrimRight(string(logs), "\n"), "\n") {
			b.WriteString("  " + line + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

type notReadyService struct{ name, state string }

// notReadyServices reads `docker compose ps --format json` — one JSON object
// per line, or one array on older Compose — for the services that are not
// up: neither running (and healthy, when they have a healthcheck) nor a
// one-shot that exited 0.
func notReadyServices(ps []byte) []notReadyService {
	var out []notReadyService
	for _, r := range parsePsRows(ps) {
		if state := notUpState(r); state != "" {
			out = append(out, notReadyService{name: r.Service, state: state})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// teardown brings the stack down + removes its volumes AND the images
// compose built for it (best-effort). The caller emits the "cleanup"
// status; docker's own output streams to stderr.
//
// ⚠️ `--rmi local` is not optional here, it is the counterpart of the
// per-run project name. Every run gets a fresh `<base>-e2e-<token>`
// project, so compose builds a fresh `<project>-<service>` image set for
// it — and `down -v --remove-orphans` reclaims containers, networks and
// volumes but NEVER images. Nothing else collects them either: the host's
// nightly reclaim runs `docker image prune -f` WITHOUT `-a` (by design —
// `-a` would delete every idle workspace's tagged images), and these are
// tagged. So the leak is unbounded, and it was: 142 `platform-e2e-*`
// images, ~11 GB, accumulated over three weeks on the shared host before
// anyone looked.
//
// `local`, not `all`: it removes only images compose named itself (a
// service with no `image:` key), which is exactly this run's build output.
// `all` would additionally drop the images the compose file NAMES —
// postgres, nats, caddy — which are shared with every other workspace on
// the box and would be re-pulled by whoever needs them next.
//
// Bounded by teardownTimeout. A `down` once hung for an hour in the docker
// daemon after a suite that passed, with every container of the project
// already gone, and held the whole e2e lane until someone killed it. A stack
// left behind is the smaller harm: the warning names it, and the reclaim
// labels let a sweep find it.
func (c *Config) teardown(files []string, project, root string) {
	full := []string{"compose"}
	for _, f := range files {
		full = append(full, "-f", f)
	}
	full = append(full, "-p", project, "--project-directory", root, "down", "-v", "--remove-orphans", "--rmi", "local")
	ctx, cancel := context.WithTimeout(context.Background(), teardownTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", full...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	_ = runCmd(cmd)
	if ctx.Err() != nil {
		fmt.Fprintf(os.Stderr, "w17ctl test: tearing down %q took over %s and was stopped; the suite's result stands. Finish it with: docker compose -p %s down -v --remove-orphans --rmi local\n",
			project, teardownTimeout, project)
	}
}

// teardownTimeout bounds teardown's `docker compose down`.
var teardownTimeout = 5 * time.Minute

// mcpEndpointPath is the HTTP path the streamable MCP transport serves on
// — `mcp.EndpointPath` in the SDK, repeated here as a literal rather than
// imported so the CLI does not pull the MCP runtime (and mcp-go with it)
// into a binary that only ever speaks to one.
//
// Discovery used to hand back a bare `http://localhost:<port>`, and every
// `initialize` against it answered 404: the server mounts its handler on
// this path, and the runner's own usage line has always said so
// (`-mcp http://localhost:8080/mcp`). Nothing caught it because no
// example published the gateway's MCP port, so auto-discovery never
// resolved an endpoint and every MCP scenario skipped — the code path was
// unreachable, and unreachable code keeps its bugs.
//
// Only the DISCOVERED url gets the path appended. An explicit `--mcp`
// stays verbatim: the flag is documented as taking the full URL, and
// appending to it would produce `/mcp/mcp`.
const mcpEndpointPath = "/mcp"

// mcpContainerPort is the gateway bundle's MCP listener container port —
// the gateway serves REST (GatewayPort, 8080) + MCP concurrently as one
// binary, publishing the MCP transport on :8081 (the codegen default
// `defaultMCPListen`, published by the gateway compose as
// `${..._MCP_HOST_PORT:-8081}:8081`). Used to auto-discover the MCP
// endpoint so MCP scenarios run without a manual --mcp.
const mcpContainerPort = 8081

// rpcContainerPort is the gateway's RPC (native gRPC) listener container
// port, `<PREFIX>_RPC_LISTEN_ADDR` (default :8082), published as
// `${..._RPC_HOST_PORT:-8082}:8082`. Mirrored, like the ports above.
const rpcContainerPort = 8082

// rpcScheme marks an RPC endpoint among the URLs this package awaits and
// follows: a gRPC listener is host:port, and grpc:// keeps it parseable
// beside the HTTP ones. The runner is given host:port (rpcAddress).
const rpcScheme = "grpc://"

// rpcAddress is an RPC endpoint as the runner dials it: host:port.
func rpcAddress(u string) string { return strings.TrimPrefix(u, rpcScheme) }

// adminContainerPort is the admin bundle's HTTP listener container port in
// the SPLIT topology, where the admin is its OWN compose service (unlike
// MCP, which shares the gateway service) — so discovery matches a service
// name before probing this port.
const adminContainerPort = 8080

// composedAdminContainerPort is where an ABSORBED admin listens when the
// project ships a composed binary: the admin keeps its own HTTP listener
// inside the shared process and the composed bundle publishes that port
// (`admin.AbsorbedListenPort`, port per surface). Mirrored — not imported — because the client holds
// no compiler types; a change to the platform's absorbed port has to be
// mirrored here, which is why the composed lane asserts the admin answers
// (`w17ctl test --transport=admin` against the composed example).
const composedAdminContainerPort = 9090

// portPublishWait bounds how long [Config.servicePort] waits for a
// container's published ports to become VISIBLE to `docker compose port`,
// and portPublishDelay is the gap between attempts.
//
// `up --wait` returning with every service Healthy does NOT order against
// port publication: a `port` query issued immediately after can still see a
// container with ZERO published ports, and the run then dies during
// discovery on a stack that is in fact fully up. Measured at ~50% of runs
// on a loaded shared box (16 cores, load ~12, ~50 foreign containers); it
// does not reproduce on an idle machine, which is
// why it read as a config error for a week.
//
// Waiting costs nothing when the ports are already up — the first attempt
// answers — and it is only ever entered on the not-ready signature below,
// never on a real misconfiguration.
var (
	portPublishWait  = 10 * time.Second
	portPublishDelay = 250 * time.Millisecond
)

// servicePort asks compose for the dynamically-assigned host port mapped
// to a service's given container port, waiting out the publish race above.
func (c *Config) servicePort(files []string, project, root, svc string, containerPort int) (int, error) {
	deadline := time.Now().Add(portPublishWait)
	for attempt := 0; ; attempt++ {
		port, notReady, err := c.servicePortOnce(files, project, root, svc, containerPort)
		if err == nil || !notReady {
			return port, err
		}
		if !time.Now().Before(deadline) {
			return 0, fmt.Errorf("%w — the container still published NO ports after %s (this is a publish race, not a bad service/port)", err, portPublishWait)
		}
		if attempt == 0 {
			// A silent multi-second pause here is indistinguishable from a
			// hang; say what is being waited for.
			c.status("waiting", fmt.Sprintf("%s reports no published ports yet — waiting up to %s for its :%d", svc, portPublishWait, containerPort),
				map[string]any{"service": svc, "container_port": containerPort})
		}
		time.Sleep(portPublishDelay)
	}
}

// servicePortOnce is one `docker compose port` attempt. notReady is true
// only for the publish-race signature — docker reporting that the
// container has no published ports AT ALL — so a genuinely wrong service
// or port still fails on the first attempt, as it should.
//
// Carries --project-directory like every other compose call here: without
// it compose takes the FIRST -f file's directory as the project root, so a
// --compose-file living in a subdirectory would resolve build contexts and
// env_file paths against a different root than the `up` that started the
// stack — a discovery failure with no relation to the ports.
func (c *Config) servicePortOnce(files []string, project, root, svc string, containerPort int) (port int, notReady bool, err error) {
	full := []string{"compose"}
	for _, f := range files {
		full = append(full, "-f", f)
	}
	full = append(full, "-p", project, "--project-directory", root, "port", svc, fmt.Sprint(containerPort))
	out, err := outputCmd(exec.Command("docker", full...))
	if err != nil {
		// Docker says exactly what went wrong here — "no port 8080/tcp for
		// container X: 4222/tcp, …" or `service "X" is not running` — and
		// dropping it left a bare "exit status 1" that names neither the
		// cause nor the fix. It is the only evidence
		// there is: the caller cannot re-derive it from the exit code.
		if msg := dockerStderr(err); msg != "" {
			return 0, portsUnpublished(msg), fmt.Errorf("discover host port (%s:%d): %w — docker: %s", svc, containerPort, err, msg)
		}
		return 0, false, fmt.Errorf("discover host port (%s:%d): %w", svc, containerPort, err)
	}
	s := strings.TrimSpace(string(out))
	i := strings.LastIndex(s, ":")
	if i < 0 {
		return 0, false, fmt.Errorf("unexpected `docker compose port` output %q", s)
	}
	if _, err := fmt.Sscanf(s[i+1:], "%d", &port); err != nil || port == 0 {
		return 0, false, fmt.Errorf("could not parse host port from %q", s)
	}
	return port, false, nil
}

// endpointReachWait bounds how long [Config.awaitReachable] waits for a
// discovered endpoint to start ACCEPTING, and endpointReachDelay is the gap
// between attempts. Sized like the publish wait above and for the same kind
// of race — a readiness the compose `up --wait` does not order against.
// Vars, not consts, so the tests can shorten the unreachable case.
var (
	endpointReachWait  = 15 * time.Second
	endpointReachDelay = 250 * time.Millisecond
)

// awaitReachable waits until every named endpoint ANSWERS, and reports
// which one did not. Endpoints with an empty URL are surfaces this project
// does not have — skipped, not failed.
//
// It used to be a bare TCP dial, defended right here as "the one question
// whose answer separates the stack is not up from the tests fail". It was
// not that question. Docker publishes a container's port as soon as the
// container RUNS, and until the process inside binds, the proxy accepts the
// connection and resets it — so `connect()` succeeds against a port nobody
// is serving. The gate was answering "did docker publish a port", which is
// true several seconds before the answer anyone wanted.
//
// The window, measured with a socket: five resets at
// 400ms intervals, then HTTP at t+2.0s. It became deterministic the day
// before, and by our own hand: dbwait stopped the server exiting on a
// database that had not finished starting, so instead of dying and taking
// its port with it, the container now sits there for the ~3s the database
// needs — publishing a port that resets every read. The fix moved the
// defect from "the port changes" to "the port answers before the app does",
// and traded 2-in-19 for every run.
//
// So the probe speaks HTTP, and ANY reply counts — 200, 404, 401, a bare
// 400, anything. That answers the objection the old comment raised without
// conceding it: naming a healthy status or a path would import opinions
// that belong to the suite, but "something spoke HTTP back" is strictly the
// TCP question plus the one bit it was missing.
func (c *Config) awaitReachable(endpoints map[string]string) error {
	names := make([]string, 0, len(endpoints))
	for name, raw := range endpoints {
		if raw != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names) // deterministic order, so the failure names the same endpoint every run
	for _, name := range names {
		now, err := c.awaitOne(name, endpoints[name])
		if err != nil {
			return err
		}
		endpoints[name] = now
	}
	return nil
}

// awaitOne waits for one endpoint and answers the URL it answered on — the
// one it was given, or the one its restarted container moved to (restart.go).
func (c *Config) awaitOne(name, raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		// Not a URL we can dial — leave it to the suite rather than
		// inventing a stack failure out of a parse error.
		return raw, nil //nolint:nilerr // see comment
	}
	host := u.Host
	if host == "" {
		return raw, nil
	}
	if strings.HasPrefix(raw, rpcScheme) {
		// A gRPC listener speaks HTTP/2 alone: an HTTP/1 GET never gets an
		// answer from it. Accepting a connection is the readiness here.
		return raw, awaitTCP(name, host)
	}
	deadline := time.Now().Add(endpointReachWait)
	announced := false
	var last error
	moves := 0
	nextResolve := time.Now().Add(endpointResolveEvery)
	// One transport per endpoint, keep-alives OFF: a reset arriving during
	// the window would otherwise poison a pooled connection and make the
	// NEXT attempt fail for a reason that has nothing to do with the
	// server's readiness.
	client := &http.Client{
		Timeout:   endpointReachDelay * 4,
		Transport: &http.Transport{DisableKeepAlives: true},
		// A redirect is an answer. Stop at the first one rather than
		// chasing it somewhere that might not be up yet.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	for {
		resp, rerr := client.Get(raw)
		if rerr == nil {
			_ = resp.Body.Close()
			return raw, nil // ANY status: something is serving this port
		}
		last = rerr
		// The port is the one discovery saw; a container that restarted
		// since holds another. Ask again — spaced, because each ask is a
		// docker round trip, and bounded in MOVES, because a port that keeps
		// moving is a restart loop the diagnosis below has to name.
		//
		// Only a MOVE spends the bound (endpointMoveMax): the same port, or
		// no answer yet, is a restart still in progress, and the asks go on
		// for the whole window.
		if c.probe != nil && moves < endpointMoveMax && !time.Now().Before(nextResolve) {
			nextResolve = time.Now().Add(endpointResolveEvery)
			if fresh, perr := c.probe.resolve(name); perr == nil && fresh != "" && !sameListener(fresh, raw) {
				moves++
				c.status("waiting", fmt.Sprintf("%s moved from %s to %s — following it", name, raw, fresh),
					map[string]any{"endpoint": name, "from": raw, "target": fresh})
				raw = fresh
				// A restarted container gets the whole window again: it is
				// starting from zero, and the bound above caps how often.
				deadline = time.Now().Add(endpointReachWait)
				continue
			}
		}
		if !time.Now().Before(deadline) {
			if c.probe != nil {
				if d := c.probe.diagnose(name); d != "" {
					// The stack DID come up — `up --wait` said so — and then
					// went away. Saying it "did not come up" sends the reader
					// to the wrong place; saying which service, and in what
					// state, sends them to the right one.
					return raw, fmt.Errorf(
						"the %s endpoint at %s stopped answering after the stack came up: %s — "+
							"the stack went away under the run (a crash, a kill or a restart loop), so the suite was not driven: %w",
						name, raw, d, last)
				}
			}
			return raw, fmt.Errorf(
				"the %s endpoint at %s never answered within %s — the stack did not come up, so NO test ran: %w",
				name, raw, endpointReachWait, last)
		}
		if !announced {
			// A silent pause here is indistinguishable from a hang.
			announced = true
			c.status("waiting", fmt.Sprintf("%s at %s is not answering yet — waiting up to %s", name, raw, endpointReachWait),
				map[string]any{"endpoint": name, "target": raw})
		}
		time.Sleep(endpointReachDelay)
	}
}

// portsUnpublished reports whether a failed `docker compose port` said the
// container has NO published ports at all — the not-ready signature, worth
// retrying:
//
//	no port 8080/tcp for container proj-core-server-1:      ← empty list
//	no port 9090/tcp for container proj-nats-1: 4222/tcp    ← wrong port
//
// The second shape means the service does not publish what was asked for.
// That is a config error with a different fix and it will never resolve
// itself, so it must keep failing immediately.
func portsUnpublished(stderr string) bool {
	if !strings.Contains(stderr, "no port ") {
		return false
	}
	_, tail, ok := strings.Cut(stderr, " for container ")
	if !ok {
		return false
	}
	// Container names carry no colon, so the first one ends the name and
	// everything after it is docker's list of what the container DOES
	// publish.
	_, published, ok := strings.Cut(tail, ":")
	return ok && strings.TrimSpace(published) == ""
}

// dockerStderr returns what a failed docker command wrote to stderr,
// flattened to a single line (compose writes multi-line diagnostics, and
// this ends up inside a one-line error). Empty when the failure carried no
// stderr — a docker that could not be started at all, or a stubbed
// outputCmd under test.
func dockerStderr(err error) string {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return ""
	}
	return strings.Join(strings.Fields(string(ee.Stderr)), " ")
}

// buildRunner cross-compiles the e2erunner test binary for the HOST
// platform inside the builder image, writing it to bin (a host path
// under the bind-mounted workspace).
func (c *Config) buildRunner(root, runnerDir, bin string) error {
	return buildRunnerBin(root, runnerDir, bin, c.Image, c.GomodVolume)
}

// buildRunnerBin is the shared cross-compile step behind both `test` (e2e)
// and `stress` (load): it builds the e2erunner host binary in the builder
// image and writes it to bin (a host path under the bind-mounted
// workspace). Both surfaces produce the SAME binary — the mode is chosen at
// run time by the flags passed to it (-stress / -target).
func buildRunnerBin(root, runnerDir, bin, image, gomodVolume string) error {
	mountRoot := workspaceMountRoot(root, runnerDir)
	script := fmt.Sprintf("apk add --no-cache git >/dev/null 2>&1; go test -c -o %s .", shSingleQuote(bin))
	args := []string{"run", "--rm",
		"-v", mountRoot + ":" + mountRoot,
		"-v", gomodVolume + ":/go/pkg/mod",
		"-w", runnerDir,
		"-e", "CGO_ENABLED=0",
		"-e", "GOOS=" + runtime.GOOS,
		"-e", "GOARCH=" + runtime.GOARCH,
	}
	args = append(args, moduleProxyEnv()...)
	cmd := exec.Command("docker", append(args, image, "sh", "-c", script)...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	return runCmd(cmd)
}

// suiteArgs are the runner's command-line flags. A runner is generated by
// whichever engine the project's codegen pin selects, so it may be older
// than this w17ctl: every flag here must exist in the oldest runner the
// console still serves (TestSuiteArgs_TheOldestRunnerTakesThem). A newer
// value goes in an environment variable, which an older runner ignores.
func (c *Config) suiteArgs(target, mcp, admin string) []string {
	args := []string{"-target", target}
	switch {
	case c.Format == "json":
		// -test.v so the testing framework doesn't buffer the runner's
		// stdout away; the JSON filter below strips the framework lines.
		args = append(args, "-format", "json", "-test.v")
	case c.Verbose:
		args = append(args, "-test.v")
	}
	// mcp is the resolved endpoint (explicit --mcp, else auto-discovered);
	// empty when the project has no MCP surface, leaving those scenarios to
	// skip.
	if mcp != "" {
		args = append(args, "-mcp", mcp)
	}
	// admin is the resolved admin-bundle endpoint; empty when the project
	// has no admin surface, leaving those scenarios to skip.
	if admin != "" {
		args = append(args, "-admin", admin)
	}
	if c.Domain != "" {
		args = append(args, "-domain", c.Domain)
	}
	if c.Transport != "" {
		args = append(args, "-transport", c.Transport)
	}
	return args
}

// keepGoingEnv is --keep-going / --max-failures for the runner. Environment
// variables rather than flags, so a runner generated before it knew them
// still starts (it then stops at the first failure, as it always did).
func (c *Config) keepGoingEnv() []string {
	if !c.KeepGoing {
		return nil
	}
	env := e2eVar("E2E_KEEP_GOING", "1")
	if c.MaxFailures > 0 {
		env = append(env, e2eVar("E2E_MAX_FAILURES", fmt.Sprint(c.MaxFailures))...)
	}
	return env
}

// runSuite runs the host binary against target exactly once — the stack
// is already healthy (docker compose up --wait guaranteed it), so any
// failure is a real one. text → stream the suite's output straight
// through. json → pass the suite `-format json` and forward only its
// valid NDJSON records to stdout, dropping the `go test` framework noise
// (=== RUN / PASS / ok …) so the stream stays clean.
func (c *Config) runSuite(bin, target, mcp, admin string) error {
	args := c.suiteArgs(target, mcp, admin)

	cmd := exec.Command(bin, args...)
	// The run is FULL: a scenario it selects whose transport has no endpoint
	// fails instead of skipping. Without it, a project whose admin or MCP
	// endpoint discovery found nothing ran its REST scenarios alone and
	// passed — the suite it declares, untested. A transport is left out of
	// the run by name, with --transport. An environment variable rather than
	// a flag, so a runner generated before it knew the switch still starts.
	cmd.Env = append(append(os.Environ(), c.suiteEnv...), e2eVar("E2E_REQUIRE_ALL", "1")...)
	cmd.Env = append(cmd.Env, c.keepGoingEnv()...)
	cmd.Stderr = os.Stderr
	if c.Format != "json" {
		cmd.Stdout = os.Stdout
		if err := cmd.Run(); err != nil {
			return runnerFailed(err, "e2e suite failed")
		}
		return nil
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024) // a fail record's error string can be large
	for sc.Scan() {
		line := sc.Bytes()
		if json.Valid(line) && bytes.Contains(line, []byte(`"type"`)) {
			fmt.Fprintln(os.Stdout, sc.Text())
		}
	}
	if err := cmd.Wait(); err != nil {
		return runnerFailed(err, "e2e suite failed")
	}
	return nil
}

// runnerFailed is the error for a runner run that did not pass. The runner
// exiting non-zero is the gate's verdict (failed tests, a violated control,
// a breached threshold): exit 5 (core.GateFailed). Anything else — the
// binary could not be started, the pipe broke — is operational (exit 1) and
// carries its cause.
func runnerFailed(err error, verdict string) error {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return core.GateFailed(errors.New(verdict))
	}
	return fmt.Errorf("%s: the runner did not run: %w", verdict, err)
}

// --- compose / workspace helpers ---------------------------------------

// resolvedComposeServices returns the fully merged service list from
// `docker compose config --services`, which resolves `include:` +
// overrides (unlike a raw top-level `services:` scan). Returns nil on any
// error (docker missing / invalid config) so the caller can fall back to
// the raw parse.
func resolvedComposeServices(composeFile, root string) []string {
	out, err := outputCmd(exec.Command("docker", "compose", "-f", composeFile, "--project-directory", root, "config", "--services"))
	if err != nil {
		return nil
	}
	var svcs []string
	for _, ln := range strings.Split(string(out), "\n") {
		if s := strings.TrimSpace(ln); s != "" {
			svcs = append(svcs, s)
		}
	}
	return svcs
}

func composeServices(composeFile string) []string {
	data, err := os.ReadFile(composeFile)
	if err != nil {
		return nil
	}
	var doc struct {
		Services map[string]any `yaml:"services"`
	}
	if yaml.Unmarshal(data, &doc) != nil {
		return nil
	}
	out := make([]string, 0, len(doc.Services))
	for s := range doc.Services {
		out = append(out, s)
	}
	return out
}

// composeBaseName derives a readable base for the run's project name:
// the compose if set, else the project directory's name.
func composeBaseName(composeFile, root string) string {
	data, err := os.ReadFile(composeFile)
	if err == nil {
		var doc struct {
			Name string `yaml:"name"`
		}
		if yaml.Unmarshal(data, &doc) == nil && doc.Name != "" {
			return composeProjectSafe(doc.Name)
		}
	}
	return composeProjectSafe(filepath.Base(root))
}

// composeProjectSafe makes s a valid compose project name, which `-p` checks
// strictly (lowercase letters, digits, `-` and `_`, starting with a letter or
// a digit): a checkout in `my.project/` or `Platform/` would otherwise stop
// the suite at compose's "invalid project name". Every other character
// becomes `-`; a name left without a leading letter or digit gets `w17`.
func composeProjectSafe(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.TrimLeft(b.String(), "-_")
	if out == "" {
		return "w17"
	}
	return out
}

// randRead is the seam tests stub to exercise randToken's fallback;
// production reads crypto/rand (which effectively never fails).
var randRead = rand.Read

func randToken() string {
	var b [4]byte
	if _, err := randRead(b[:]); err != nil {
		return "run"
	}
	return hex.EncodeToString(b[:])
}

// workspaceMountRoot returns the directory to bind-mount for the build:
// the smallest dir containing the project root, the e2erunner, and every
// module a go.work above the runner references. No go.work → the project
// root.
func workspaceMountRoot(projectRoot, runnerDir string) string {
	wf := findGoWork(runnerDir)
	if wf == "" {
		return projectRoot
	}
	data, err := os.ReadFile(wf)
	if err != nil {
		return projectRoot
	}
	work, err := modfile.ParseWork(wf, data, nil)
	if err != nil {
		return projectRoot
	}
	workDir := filepath.Dir(wf)
	dirs := []string{projectRoot, workDir}
	for _, u := range work.Use {
		dirs = append(dirs, filepath.Clean(filepath.Join(workDir, filepath.FromSlash(u.Path))))
	}
	return commonAncestor(dirs)
}

func findGoWork(start string) string {
	dir := start
	for {
		p := filepath.Join(dir, "go.work")
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func commonAncestor(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	sep := string(filepath.Separator)
	common := strings.Split(filepath.Clean(paths[0]), sep)
	for _, p := range paths[1:] {
		parts := strings.Split(filepath.Clean(p), sep)
		n := len(common)
		if len(parts) < n {
			n = len(parts)
		}
		i := 0
		for i < n && common[i] == parts[i] {
			i++
		}
		common = common[:i]
	}
	res := strings.Join(common, sep)
	if res == "" {
		return sep
	}
	return res
}

func shSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// moduleProxyEnv hands the module proxy settings of the caller's environment
// to the container that builds the runner: a project behind a mirror, or a
// CI job serving its own module cache, downloads through it there too.
// Unset ones are left unset, so the container keeps Go's defaults.
func moduleProxyEnv() []string {
	var out []string
	for _, k := range []string{"GOPROXY", "GOSUMDB", "GODEBUG"} {
		if os.Getenv(k) != "" {
			out = append(out, "-e", k)
		}
	}
	return out
}

// PostgresTmpfsEnv sets where `w17ctl test` keeps the stack's Postgres data:
// unset = in memory on CI (CI=true, as GitHub Actions and GitLab set it), on
// the volume elsewhere; `off` = always the volume; `on` or a size (`512m`,
// `1g`) = in memory, that large.
const PostgresTmpfsEnv = "W17_TEST_PG_TMPFS"

// defaultPostgresTmpfs bounds the in-memory data of one run: a suite's
// database is small, and the bound keeps a runaway test from taking the
// machine's memory.
const defaultPostgresTmpfs = "256m"

var tmpfsSize = regexp.MustCompile(`^[1-9][0-9]*[kmg]$`)

// postgresTmpfs is the tmpfs size for the stack's Postgres data, or "" to
// keep the volume.
func postgresTmpfs(getenv func(string) string) (string, error) {
	switch v := strings.ToLower(strings.TrimSpace(getenv(PostgresTmpfsEnv))); {
	case v == "":
		if getenv("CI") == "true" {
			return defaultPostgresTmpfs, nil
		}
		return "", nil
	case v == "off":
		return "", nil
	case v == "on":
		return defaultPostgresTmpfs, nil
	case tmpfsSize.MatchString(v):
		return v, nil
	default:
		return "", fmt.Errorf("%s=%q: want off, on, or a size like 512m", PostgresTmpfsEnv, v)
	}
}

// awaitTCP waits until host accepts a connection, within endpointReachWait.
func awaitTCP(name, host string) error {
	deadline := time.Now().Add(endpointReachWait)
	for {
		conn, err := net.DialTimeout("tcp", host, endpointReachDelay*4)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the stack came up, but %s (%s) never accepted a connection within %s: %w", name, host, endpointReachWait, err)
		}
		time.Sleep(endpointReachDelay)
	}
}
