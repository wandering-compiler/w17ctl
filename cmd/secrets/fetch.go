package secrets

// A deploy's values: what the console holds for an environment, fetched by
// the environment's deploy bot and checked against the stack the deploy runs.
// The console is the only source of an environment's values (decision
// secrets-env-and-bot-tokens-in-the-console, "the console is the only
// source"); `w17ctl deploy` and the generated deploy workflows both take them
// from here.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/term"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wandering-compiler/w17ctl/internal/core"
	"github.com/wandering-compiler/w17ctl/internal/lockfile"
	"github.com/wandering-compiler/w17ctl/internal/storageclient"

	"github.com/wandering-compiler/sdk/go/service/secret/sopsenv"

	secretspb "github.com/wandering-compiler/sdk/go/pb/consoleapi/secrets"
)

// DeployEnv is an environment's values, one file per service of the stack.
type DeployEnv struct {
	Files []DeployEnvFile
	// Warnings are what the console holds and the deploy does not use, said
	// but not refused: a value for a key the stack's compose sets itself.
	Warnings []string
}

// DeployEnvFile is one service's values: Body is its <service>.env as the
// server's bash reads it, Values the same values unquoted.
type DeployEnvFile struct {
	Service string
	Body    []byte
	Values  map[string]string
}

// reServiceName is the console's service-name rule; a name from the console
// that does not match it never reaches a path.
var reServiceName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// FetchDeployEnv asks the console for the environment's values and checks
// them against the stack about to run (servicesDir, the rendered
// deploy/<env>/services): every key a service's .env.example names must be
// set, and every value passes valuesProblems. A value nothing in the stack
// declares (a key or a service set ahead of the release that brings it) is
// left out and named in Warnings, or refused when strict. Every service
// gets a file, so a value unset on the console leaves the target with it too.
//
// The fetch is a machine account's (the console refuses a person): W17_TOKEN
// names the environment's deploy bot, given Deploy access to the environment
// on the project's page. ref, the commit being deployed, is recorded with the
// fetch.
func FetchDeployEnv(lockPath, console, env, servicesDir, ref string, strict bool) (*DeployEnv, error) {
	lk, err := lockfile.Load(lockPath)
	if err != nil {
		return nil, err
	}
	if lk.ProjectID == "" {
		return nil, fmt.Errorf("%s names no project", lockPath)
	}
	expected, err := expectedKeys(servicesDir)
	if err != nil {
		return nil, err
	}
	sc, err := storageclient.DialStorageFn(console)
	if err != nil {
		return nil, err
	}
	defer sc.Close()
	ctx, cancel := core.ClientCtx()
	defer cancel()
	resp, err := sc.ES.FetchEnvironmentSecrets(ctx, &secretspb.FetchEnvironmentSecretsReq{ProjectId: lk.ProjectID, Environment: env, DeployRef: ref})
	if status.Code(err) == codes.PermissionDenied || status.Code(err) == codes.Unauthenticated {
		return nil, fmt.Errorf("the console hands an environment's values to its deploy bot — set W17_TOKEN (W17_FETCH_TOKEN "+
			"under w17ctl deploy) to the token of a machine account given Deploy access to %s on the project's page; "+
			"or read them as yourself with a read code (secrets fetch --read; w17ctl deploy does that with no W17_FETCH_TOKEN): %w", env, err)
	}
	if err != nil {
		return nil, fmt.Errorf("fetching %s's values from the console: %w", env, err)
	}
	set, err := deploySetKeys(servicesDir)
	if err != nil {
		return nil, err
	}
	stores, err := readStores(servicesDir)
	if err != nil {
		return nil, err
	}
	renamed, err := renamedKeys(servicesDir)
	if err != nil {
		return nil, err
	}
	// Global values reach each service that declares the key and holds no
	// value of its own (the service's own wins); one no service declares
	// reaches nobody.
	services, unused := withGlobals(resp.GetServices(), resp.GetGlobals(), expected)
	for _, k := range unused {
		fmt.Fprintf(core.Stderr, "secrets: the global value %s of %s is declared by no service — delivered to none\n", k, env)
	}
	out, err := buildDeployEnvStores(env, expected, set, stores, renamed, services, strict)
	if err != nil {
		return nil, err
	}
	if err := checkTypes(out, env, servicesDir); err != nil {
		return nil, err
	}
	return out, withPageCacheWarnings(out, env, servicesDir)
}

// ReadDeployEnv is FetchDeployEnv for a person: the values are read under a
// read code minted on the project's page after the password step-up (one
// code, every service), each sealed to a key pair made for this one read, and
// checked against the stack the same way. ref is not recorded: a read is the
// reader's, not a deploy's.
func ReadDeployEnv(lockPath, console, env, servicesDir, _ string, strict bool) (*DeployEnv, error) {
	lk, err := lockfile.Load(lockPath)
	if err != nil {
		return nil, err
	}
	if lk.ProjectID == "" {
		return nil, fmt.Errorf("%s names no project", lockPath)
	}
	expected, err := expectedKeys(servicesDir)
	if err != nil {
		return nil, err
	}
	code, err := grantCode(env, term.IsTerminal(int(os.Stdin.Fd())),
		"Read code for %s (the console: the project's page → Create read code): ")
	if err != nil {
		return nil, err
	}
	sc, err := storageclient.DialStorageFn(console)
	if err != nil {
		return nil, err
	}
	defer sc.Close()
	ctx, cancel := core.ClientCtx()
	defer cancel()
	services, err := readAndOpenServices(ctx, sc.ES, lk.ProjectID, env, "", code, nil)
	if err != nil {
		return nil, fmt.Errorf("reading %s's values from the console: %w", env, err)
	}
	set, err := deploySetKeys(servicesDir)
	if err != nil {
		return nil, err
	}
	stores, err := readStores(servicesDir)
	if err != nil {
		return nil, err
	}
	renamed, err := renamedKeys(servicesDir)
	if err != nil {
		return nil, err
	}
	// A read answers the global values as the service _global.
	var own []*secretspb.ServiceSecrets
	var globals []*secretspb.SecretValue
	for _, s := range services {
		if s.GetService() == GlobalService {
			globals = append(globals, s.GetValues()...)
			continue
		}
		own = append(own, s)
	}
	services, _ = withGlobals(own, globals, expected)
	out, err := buildDeployEnvStores(env, expected, set, stores, renamed, services, strict)
	if err != nil {
		return nil, err
	}
	if err := checkTypes(out, env, servicesDir); err != nil {
		return nil, err
	}
	return out, withPageCacheWarnings(out, env, servicesDir)
}

// expectedKeys reads the keys each service of the stack declares in its
// rendered .env.example.
func expectedKeys(servicesDir string) (map[string][]string, error) {
	examples, _ := filepath.Glob(filepath.Join(servicesDir, "*", ".env.example"))
	if len(examples) == 0 {
		return nil, fmt.Errorf("%s holds no service .env.example to check the console's values against — `w17ctl codegen` renders them", servicesDir)
	}
	out := map[string][]string{}
	for _, ex := range examples {
		b, err := os.ReadFile(ex) // #nosec G304 -- the project's own rendered file
		if err != nil {
			return nil, err
		}
		lines, err := sopsenv.Parse(b)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", ex, err)
		}
		svc := filepath.Base(filepath.Dir(ex))
		out[svc] = []string{}
		for _, l := range lines {
			if !l.Comment {
				out[svc] = append(out[svc], l.Key)
			}
		}
	}
	return out, nil
}

// reDeploySet is the note the stack writes in place of a key its compose sets
// itself (`# KEY: set by the deploy, not the console`, or a note of the same
// opening the stack had already written above it).
var reDeploySet = regexp.MustCompile(`^#\s*([A-Za-z_][A-Za-z0-9_]*):\s*set by the deploy\b`)

// deploySetKeys reads, per service, the keys its rendered .env.example says
// the deploy sets itself. The console may still hold a value for one — set
// before the stack took the key over — and that value is not used: the
// compose's `environment:` wins over the env file.
func deploySetKeys(servicesDir string) (map[string]map[string]bool, error) {
	examples, _ := filepath.Glob(filepath.Join(servicesDir, "*", ".env.example"))
	out := map[string]map[string]bool{}
	for _, ex := range examples {
		b, err := os.ReadFile(ex) // #nosec G304 -- the project's own rendered file
		if err != nil {
			return nil, err
		}
		svc := filepath.Base(filepath.Dir(ex))
		for _, line := range strings.Split(string(b), "\n") {
			if m := reDeploySet.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
				if out[svc] == nil {
					out[svc] = map[string]bool{}
				}
				out[svc][m[1]] = true
			}
		}
	}
	return out, nil
}

// buildDeployEnv is buildDeployEnvWith for a stack whose compose sets no key
// of its own.
func buildDeployEnv(env string, expected map[string][]string, services []*secretspb.ServiceSecrets) (*DeployEnv, error) {
	return buildDeployEnvWith(env, expected, nil, services, true)
}

// buildDeployEnvWith checks the fetched values against the declared keys and
// the value checks, and renders one file per declared service. A value for a
// key the deploy sets itself (deploySet) is left out and named in Warnings:
// it never reached the service, so a deploy is no reason to stop over it —
// which is what it was when a release of the stack took a key over that the
// console already held.
//
// A value the stack does not declare at all — a key no .env.example names, or
// a whole service the stack has none of — is left out the same way, and named
// in Warnings: it is what a value set AHEAD of the release that declares it
// looks like, and one environment serves every branch, so refusing it broke
// the deploy of the release before. A key too many reaches
// no service; a key missing is what a deploy must stop on. strict (`--strict`)
// refuses it as before.
func buildDeployEnvWith(env string, expected map[string][]string, deploySet map[string]map[string]bool, services []*secretspb.ServiceSecrets, strict bool) (*DeployEnv, error) {
	return buildDeployEnvStores(env, expected, deploySet, nil, nil, services, strict)
}

// renamedMarker heads the line a shared variable's old names are marked by in
// a service's rendered .env.example (`# renamed <NEW> <OLD>…`; codegen's
// envcontract.RenamedMarker): the broker's W17_BUS_*_DSN, a global setting's
// GLOBAL_<AS>.
const renamedMarker = "# renamed "

// renamedKeys reads, per service, the old names of the shared variables its
// rendered .env.example marks: renamed[svc][old] = new.
func renamedKeys(servicesDir string) (map[string]map[string]string, error) {
	examples, _ := filepath.Glob(filepath.Join(servicesDir, "*", ".env.example"))
	out := map[string]map[string]string{}
	for _, ex := range examples {
		b, err := os.ReadFile(ex) // #nosec G304 -- the project's own rendered file
		if err != nil {
			return nil, err
		}
		svc := filepath.Base(filepath.Dir(ex))
		for _, line := range strings.Split(string(b), "\n") {
			rest, ok := strings.CutPrefix(strings.TrimSpace(line), renamedMarker)
			if !ok {
				continue
			}
			f := strings.Fields(rest)
			if len(f) < 2 || !reKeyName.MatchString(f[0]) {
				continue
			}
			for _, old := range f[1:] {
				if old == f[0] || !reKeyName.MatchString(old) {
					continue
				}
				if out[svc] == nil {
					out[svc] = map[string]string{}
				}
				if _, dup := out[svc][old]; !dup {
					out[svc][old] = f[0]
				}
			}
		}
	}
	return out, nil
}

// reKeyName is an env var name, as a marker names one.
var reKeyName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// buildDeployEnvStores is buildDeployEnvWith for a stack whose services open
// stores (their .env.example markers, readStores): a store's value the console
// still holds under a 0.2 name is delivered under W17_STORE_<NAME>_DSN
// (storeLegacy), and the services of one store must hold one value for it
// (splitStores). A value held under an old name of a shared variable
// (renamed, renamedKeys) is delivered under its new one.
func buildDeployEnvStores(env string, expected map[string][]string, deploySet map[string]map[string]bool, stores serviceStores, renamedBy map[string]map[string]string, services []*secretspb.ServiceSecrets, strict bool) (*DeployEnv, error) {
	undeclared := func(msg string) []string {
		if strict {
			return []string{msg}
		}
		return nil
	}
	var out = &DeployEnv{}
	got := map[string][]*secretspb.SecretValue{}
	var problems []string
	for _, s := range services {
		if !reServiceName.MatchString(s.GetService()) {
			return nil, fmt.Errorf("the console answered a service named %q, which is no service name", s.GetService())
		}
		if _, ok := expected[s.GetService()]; !ok {
			msg := fmt.Sprintf("%s: the console holds values for it, and the stack has no such service (`w17ctl secrets unset --env %s %s KEY`)", s.GetService(), env, s.GetService())
			problems = append(problems, undeclared(msg)...)
			if !strict {
				out.Warnings = append(out.Warnings, msg+" — not delivered")
			}
			continue
		}
		got[s.GetService()] = s.GetValues()
	}
	names := make([]string, 0, len(expected))
	for svc := range expected {
		names = append(names, svc)
	}
	sort.Strings(names)
	values := map[string]map[string]string{}
	missing := false
	for _, svc := range names {
		declared := map[string]bool{}
		for _, k := range expected[svc] {
			declared[k] = true
		}
		var sw, sp []string
		got[svc], sw, sp = storeLegacy(env, svc, stores[svc], declared, got[svc])
		out.Warnings = append(out.Warnings, sw...)
		problems = append(problems, sp...)
		// A key the 0.3 contract renamed (contract review B24: an egress
		// client's DSN is W17_EGRESS_<NAME>_DSN, W17_CLIENT_<NAME>_DSN
		// before) is still delivered from a value set under its 0.2 name,
		// under the new one, until w17 0.4 — the environment deploys
		// without re-setting its secrets, and is told which to rename.
		renamed := map[string]string{} // 0.2 name → 0.3 name declared here
		for _, k := range expected[svc] {
			if old, ok := legacySecretName(k); ok {
				renamed[old] = k
			}
		}
		// A shared variable's old names (the broker's per-bundle DSNs, a
		// setting declared global), as the stack marks them.
		for old, nk := range renamedBy[svc] {
			if declared[nk] {
				if _, ok := renamed[old]; !ok {
					renamed[old] = nk
				}
			}
		}
		setNew := map[string]bool{}
		for _, v := range got[svc] {
			setNew[v.GetKey()] = true
		}
		var kept []*secretspb.SecretValue
		for _, v := range got[svc] {
			if nk, ok := renamed[v.GetKey()]; ok && !declared[v.GetKey()] {
				if setNew[nk] {
					out.Warnings = append(out.Warnings, fmt.Sprintf("%s: %s is the old name of %s, which is set — the old value is not used (`w17ctl secrets unset --env %s %s %s`)", svc, v.GetKey(), nk, env, svc, v.GetKey()))
					continue
				}
				out.Warnings = append(out.Warnings, fmt.Sprintf("%s: %s is delivered as %s, its new name — set it under that name (`w17ctl secrets set --env %s %s %s`); w17 0.4 delivers only the new name", svc, v.GetKey(), nk, env, svc, nk))
				v = &secretspb.SecretValue{Key: nk, Value: v.GetValue()}
				kept = append(kept, v)
				continue
			}
			if !declared[v.GetKey()] && !deploySet[svc][v.GetKey()] {
				msg := fmt.Sprintf("%s: %s is set on the console and %s's .env.example does not declare it (`w17ctl secrets unset --env %s %s %s`)", svc, v.GetKey(), svc, env, svc, v.GetKey())
				problems = append(problems, undeclared(msg)...)
				if !strict {
					out.Warnings = append(out.Warnings, msg+" — not delivered")
				}
				continue
			}
			if deploySet[svc][v.GetKey()] {
				out.Warnings = append(out.Warnings, fmt.Sprintf("%s: %s is set on the console, and the deploy sets it itself — the console's value is not used (`w17ctl secrets unset --env %s %s %s`)", svc, v.GetKey(), env, svc, v.GetKey()))
				continue
			}
			if v.GetKey() == deviceKeyVar {
				// Either form is accepted; the deploys read the one-line one.
				v.Value = normalizeDeviceKey(v.GetValue())
			}
			kept = append(kept, v)
		}
		got[svc] = kept
		have := map[string]bool{}
		values[svc] = map[string]string{}
		for _, v := range got[svc] {
			have[v.GetKey()] = true
			values[svc][v.GetKey()] = v.GetValue()
		}
		fallback := map[string]storeUse{}
		for _, u := range stores[svc] {
			fallback[u.EnvKey] = u
		}
		for _, k := range expected[svc] {
			// A key the file declares under a `set by the deploy` note: the
			// deploy provides it, and the console's value, if any, was left
			// out above.
			if have[k] || deploySet[svc][k] {
				continue
			}
			if u, ok := fallback[k]; ok {
				// Through 0.3 the service reads the store's 0.2 variables in
				// place of an unset W17_STORE_<NAME>_DSN (lib/storage's
				// Legacy). Only a variable the deploy itself sets reaches it
				// that way: one noted `set by the deploy`, or the DPoP Redis
				// DSN the swarm deploy injects without a note. A `# legacy`
				// line alone proves nothing — codegen writes one for every
				// object store, and no deploy sets those — so such a store
				// with no value under either name is refused like any key.
				if old, noted, ok := deploySuppliedLegacy(u, deploySet[svc]); ok {
					out.Warnings = append(out.Warnings, storeFallbackWarning(env, svc, u, old, noted))
					continue
				}
			}
			missing = true
			problems = append(problems, fmt.Sprintf("%s: %s is not set (`w17ctl secrets set --env %s %s %s`)", svc, k, env, svc, k))
		}
		out.Files = append(out.Files, DeployEnvFile{Service: svc, Body: EnvFile(got[svc]), Values: values[svc]})
	}
	problems = append(problems, valuesProblems(values)...)
	problems = append(problems, splitStores(env, stores, values)...)
	if len(problems) > 0 {
		sort.Strings(problems)
		msg := fmt.Sprintf("the console's values for %s are not ready for a deploy:\n  %s", env, strings.Join(problems, "\n  "))
		if missing {
			// Every key a service's .env.example declares needs a value,
			// an optional one included (a plugin's secret the deployment
			// does not use, an egress client it does not call): empty is
			// a value, and `secrets set` takes one only on purpose.
			msg += "\n(a key this deployment leaves empty is set empty: `w17ctl secrets set --allow-empty --env " + env + " SERVICE KEY`, with an empty answer)"
		}
		return nil, errors.New(msg)
	}
	return out, nil
}

// WriteDir writes every service's values into dir: as <service>.env, or as
// <service>.json (one flat object) with asJSON — what the cloud deploy
// scripts read. dir is created 0700 when it does not exist, and must be empty
// when it does: a file an earlier run left there would be delivered with
// these. Each file is created new, mode 0600; a failure removes what this
// call wrote, so the directory never holds part of an environment.
func (e *DeployEnv) WriteDir(dir string, asJSON bool) (err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if entries, err := os.ReadDir(dir); err != nil {
		return err
	} else if len(entries) > 0 {
		return fmt.Errorf("%s is not empty — write the values into a directory of their own", dir)
	}
	var written []string
	defer func() {
		if err != nil {
			for _, p := range written {
				_ = os.Remove(p)
			}
		}
	}()
	for _, f := range e.Files {
		name, body := f.Service+".env", f.Body
		if asJSON {
			js, err := json.Marshal(f.Values)
			if err != nil {
				return err
			}
			name, body = f.Service+".json", js
		}
		p := filepath.Join(dir, name)
		out, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- a service name of the rendered stack
		if err != nil {
			return err
		}
		written = append(written, p)
		_, werr := out.Write(body)
		if cerr := out.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			return werr
		}
	}
	return nil
}

// FetchCmd is `w17ctl secrets fetch --env E --out DIR`: the deploy bot's
// fetch, for a deploy workflow. Nothing is written unless every value passes.
type FetchCmd struct {
	Env        string `name:"env" required:"" help:"Environment (environments.<env> in w17/infra.yaml)."`
	Read       bool   `name:"read" help:"Read the values as yourself, with a read code (the project's page → Create read code, or $W17_SECRETS_CODE), instead of as a deploy bot — a deploy from your own machine with no bot."`
	Out        string `name:"out" short:"o" placeholder:"DIR" help:"Directory to write <service>.env (mode 0600) into."`
	Check      bool   `name:"check" help:"Check the console's values against the stack and write nothing: what a deploy would refuse, refused now. Prints no value."`
	Strict     bool   `name:"strict" help:"Refuse a value the stack does not declare (a key no .env.example names, a service the stack has none of) instead of leaving it out with a warning. A value set ahead of the release that declares it is then refused until that release."`
	FileFormat string `name:"file-format" enum:"env,json" default:"env" help:"What --out holds: env = <service>.env (dotenv lines), json = <service>.json (one flat object of the values) — the cloud deploy scripts' form. (Not --format: that is the machine-output flag.)"`
	// JSON is the deprecated spelling of --file-format json, until 0.4.
	JSON     bool   `name:"json" hidden:"" help:"Deprecated — use --file-format json."`
	Ref      string `name:"ref" env:"GITHUB_SHA" help:"The commit being deployed, recorded with the fetch."`
	LockPath string `name:"lock" placeholder:"PATH" default:"w17/lock.yaml" help:"Path to the lock file (the project the values belong to)."`
	Console  string `name:"console" placeholder:"grpcs://HOST:PORT" env:"W17_CONSOLE_ADDR" help:"gRPC endpoint of the console. Optional — falls back to the console you are logged in to, then the binary's compile-time default."`
}

func (c *FetchCmd) Run() error {
	abs, err := filepath.Abs(c.LockPath)
	if err != nil {
		return err
	}
	servicesDir := filepath.Join(filepath.Dir(filepath.Dir(abs)), "deploy", c.Env, "services")
	fetch := FetchDeployEnv
	if c.Read {
		fetch = ReadDeployEnv
	}
	if c.Out == "" && !c.Check {
		return fmt.Errorf("secrets fetch: name a directory to write the values into (--out DIR), or --check to only check them")
	}
	env, err := fetch(c.LockPath, c.Console, c.Env, servicesDir, c.Ref, c.Strict)
	if err != nil {
		return fmt.Errorf("secrets fetch: %w", err)
	}
	for _, w := range env.Warnings {
		fmt.Fprintf(core.Stderr, "secrets fetch: warning: %s\n", w)
	}
	if c.Check {
		fmt.Fprintf(core.Stdout, "secrets fetch: %d service(s) of %s ready for a deploy\n", len(env.Files), c.Env)
		return nil
	}
	asJSON := c.FileFormat == "json"
	if c.JSON {
		core.Deprecated("`secrets fetch --json`", "--file-format json")
		asJSON = true
	}
	if err := env.WriteDir(c.Out, asJSON); err != nil {
		return fmt.Errorf("secrets fetch: %w", err)
	}
	fmt.Fprintf(core.Stdout, "secrets fetch: %d service(s) of %s → %s\n", len(env.Files), c.Env, c.Out)
	return nil
}

// legacySecretName is the 0.2 name of a secret key the 0.3 contract
// renamed: an egress client's DSN (B24).
func legacySecretName(key string) (string, bool) {
	name, ok := strings.CutPrefix(key, "W17_EGRESS_")
	if !ok || !strings.HasSuffix(name, "_DSN") {
		return "", false
	}
	return "W17_CLIENT_" + name, true
}

// storeLegacy delivers a store's value the console still holds for svc under
// one of the store's 0.2 variables (its `# legacy` lines) as the store's
// W17_STORE_<NAME>_DSN, with one warning naming both, through 0.3 — the
// environment deploys without re-setting its secrets. The 0.2 names carry a
// bundle prefix the store's variable lacks, which is why the markers name
// them. When the new key is set the old value is not used (and said so); two
// old names of one store holding different values are refused, naming both:
// they are one store now. A 0.2 name the service still declares is its own
// key, left alone.
func storeLegacy(env, svc string, uses []storeUse, declared map[string]bool, vals []*secretspb.SecretValue) ([]*secretspb.SecretValue, []string, []string) {
	if len(uses) == 0 {
		return vals, nil, nil
	}
	held := map[string]string{}
	for _, v := range vals {
		held[v.GetKey()] = v.GetValue()
	}
	drop := map[string]bool{}
	var add []*secretspb.SecretValue
	var warnings, problems []string
	for _, u := range uses {
		var set []string
		for _, old := range u.Legacy {
			if _, ok := held[old]; ok && !declared[old] {
				set = append(set, old)
				drop[old] = true
			}
		}
		if len(set) == 0 {
			continue
		}
		if _, ok := held[u.EnvKey]; ok {
			for _, old := range set {
				warnings = append(warnings, fmt.Sprintf("%s: %s is the 0.2 name of store %s's %s, which is set — the old value is not used (`w17ctl secrets unset --env %s %s %s`)", svc, old, u.Name, u.EnvKey, env, svc, old))
			}
			continue
		}
		for _, old := range set[1:] {
			if held[old] != held[set[0]] {
				problems = append(problems, fmt.Sprintf("%s: %s and %s are both 0.2 names of store %s and hold different values — one store is one place: set %s (`w17ctl secrets set --env %s --store %s`)", svc, set[0], old, u.Name, u.EnvKey, env, u.Name))
				break
			}
		}
		warnings = append(warnings, fmt.Sprintf("%s: %s is delivered as %s, store %s's 0.3 variable — set it under that name (`w17ctl secrets set --env %s --store %s`); w17 0.4 delivers only the new name", svc, set[0], u.EnvKey, u.Name, env, u.Name))
		add = append(add, &secretspb.SecretValue{Key: u.EnvKey, Value: held[set[0]]})
	}
	out := make([]*secretspb.SecretValue, 0, len(vals)+len(add))
	for _, v := range vals {
		if !drop[v.GetKey()] {
			out = append(out, v)
		}
	}
	return append(out, add...), warnings, problems
}

// dpopRedisSuffix ends a surface's 0.2 DPoP Redis variable
// (<P>_DPOP_REDIS_DSN), which the swarm deploy sets itself and which the
// .env.example therefore never notes.
const dpopRedisSuffix = "_DPOP_REDIS_DSN"

// deploySuppliedLegacy names the store's 0.2 variable the deploy itself
// sets, so the service reads it in place of an unset W17_STORE_<NAME>_DSN:
// one the .env.example notes as `set by the deploy` (noted), or a KV
// store's <P>_DPOP_REDIS_DSN. ok is false when nothing the deploy delivers
// stands in for the store.
func deploySuppliedLegacy(u storeUse, deploySet map[string]bool) (old string, noted, ok bool) {
	for _, l := range u.Legacy {
		if deploySet[l] {
			return l, true, true
		}
	}
	if u.Kind == "KV" {
		for _, l := range u.Legacy {
			if strings.HasSuffix(l, dpopRedisSuffix) {
				return l, false, true
			}
		}
	}
	return "", false, false
}

// storeFallbackWarning says that store u is not set on the console and that
// the service reads the 0.2 variable old, which the deploy sets, in its place.
func storeFallbackWarning(env, svc string, u storeUse, old string, noted bool) string {
	if noted {
		return fmt.Sprintf("%s: %s (store %s) is not set on the console — the deploy sets its 0.2 variable %s, which the service reads in its place through 0.3; set the store before w17 0.4 (`w17ctl secrets set --env %s --store %s`)", svc, u.EnvKey, u.Name, old, env, u.Name)
	}
	return fmt.Sprintf("%s: %s (store %s) is not set on the console — through 0.3 the service reads its 0.2 variable %s in its place, so the deploy must set that (a swarm deploy sets a surface's _DPOP_REDIS_DSN itself), or the service refuses to start naming %s; set the store (`w17ctl secrets set --env %s --store %s`)", svc, u.EnvKey, u.Name, old, u.EnvKey, env, u.Name)
}

// splitStores refuses a store whose services hold different values for its
// variable: a store is one physical place, so a split is two places one name
// stands for. Values that name the same place pass — byte for byte once their
// credentials are taken out (storePlace), so one service may hold a narrower
// credential than another (the file GC's job one that can only delete). It
// names the store and the services, grouped by the place they hold — never a
// value.
func splitStores(env string, stores serviceStores, values map[string]map[string]string) []string {
	svcs, keys := stores.openers()
	var problems []string
	for _, name := range stores.names() {
		var order []string
		groups := map[string][]string{}
		for _, svc := range svcs[name] {
			v, ok := values[svc][keys[name]]
			if !ok {
				continue // not set: reported as missing
			}
			v = storePlace(v)
			if _, seen := groups[v]; !seen {
				order = append(order, v)
			}
			groups[v] = append(groups[v], svc)
		}
		if len(order) < 2 {
			continue
		}
		parts := make([]string, 0, len(order))
		for _, v := range order {
			parts = append(parts, strings.Join(groups[v], ", "))
		}
		problems = append(problems, fmt.Sprintf("store %s: its services hold different values for %s (%s) — one store is one place, every service that opens it needs the identical value: set it once for all of them (`w17ctl secrets set --env %s --store %s`)", name, keys[name], strings.Join(parts, " | "), env, name))
	}
	return problems
}

// storeCredentialParams are the query parameters of a store's URL that carry
// a credential rather than name the place (azblob's key, sas and client_id).
var storeCredentialParams = []string{"key", "sas", "client_id"}

// storePlace is a store's value without its credentials: the user part of the
// URL (an S3 key pair, a Redis password) and storeCredentialParams. A value
// that does not parse as a URL with a scheme is compared whole.
func storePlace(v string) string {
	u, err := url.Parse(v)
	if err != nil || u.Scheme == "" || u.Scheme == "file" {
		return v
	}
	u.User = nil
	if u.RawQuery != "" {
		q := u.Query()
		for _, k := range storeCredentialParams {
			q.Del(k)
		}
		u.RawQuery = q.Encode()
	}
	return u.String()
}

// withPageCacheWarnings adds to out a warning per gateway that renders a
// frontend for bots without a shared page cache in env: no alias of feature
// SSR_PAGE_CACHE, or its store's variable empty (pagecache.go).
func withPageCacheWarnings(out *DeployEnv, env, servicesDir string) error {
	caches, err := readPageCaches(servicesDir)
	if err != nil {
		return err
	}
	values := map[string]map[string]string{}
	for _, f := range out.Files {
		values[f.Service] = f.Values
	}
	set := func(svc, key string) bool { return values[svc][key] != "" }
	for _, n := range pageCacheNotes(env, caches, set) {
		if !n.OK { // a fine one is said by secrets list --check, not by a deploy
			out.Warnings = append(out.Warnings, n.Text)
		}
	}
	return nil
}

// checkTypes refuses a delivery with a value its type refuses (types.go):
// the binary would refuse to boot with it.
func checkTypes(out *DeployEnv, env, servicesDir string) error {
	types, err := readTypeMarkers(servicesDir)
	if err != nil {
		return err
	}
	values := map[string]map[string]string{}
	for _, f := range out.Files {
		values[f.Service] = f.Values
	}
	wrong := typeProblems(env, types, func(svc, key string) (string, bool) {
		v, ok := values[svc][key]
		return v, ok
	})
	if len(wrong) > 0 {
		return fmt.Errorf("%d value(s) of %s the binary would refuse at boot:\n  %s", len(wrong), env, strings.Join(wrong, "\n  "))
	}
	return nil
}
