package secrets

// An environment's env values and secrets, held by the console:
// `w17ctl secrets set|unset|list`. A value is SEALED here,
// on this machine, to a write grant only the console can open, and sent in
// that form (decision secrets-env-and-bot-tokens-in-the-console, "Sealed
// writes"); nothing here stores or prints one, and reading a value back is not
// offered.

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/wandering-compiler/w17ctl/internal/core"
	"github.com/wandering-compiler/w17ctl/internal/lockfile"
	"github.com/wandering-compiler/w17ctl/internal/storageclient"

	"github.com/wandering-compiler/sdk/go/service/secret/sopsenv"
	"golang.org/x/term"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wandering-compiler/sdk/go/lib/secretseal"
	consolerpcpb "github.com/wandering-compiler/sdk/go/pb/consoleapi/rpc"
	secretspb "github.com/wandering-compiler/sdk/go/pb/consoleapi/secrets"
)

// consoleFlags are what every console-held secrets command needs: the
// environment, the lock (the project it belongs to) and the console.
type consoleFlags struct {
	Env      string `name:"env" required:"" help:"Environment (environments.<env> in w17/infra.yaml)."`
	LockPath string `name:"lock" placeholder:"PATH" default:"w17/lock.yaml" help:"Path to the lock file (the project the values belong to)."`
	Console  string `name:"console" placeholder:"grpcs://HOST:PORT" env:"W17_CONSOLE_ADDR,CONSOLE_STORAGE_ADDR" help:"Console endpoint. Defaults to the logged-in console."`
}

// checkEnvironment refuses an environment w17/infra.yaml does not declare: a
// typo would otherwise write values no deploy ever reads.
func (f consoleFlags) checkEnvironment() error {
	view, err := core.DescribeInfraAt("", f.Console, f.LockPath, false, "")
	if err != nil {
		return err
	}
	var names []string
	for _, e := range view.GetInfra().GetEnvironments() {
		if e.GetName() == f.Env {
			return nil
		}
		names = append(names, e.GetName())
	}
	return fmt.Errorf("w17/infra.yaml declares no environment %q (it declares: %s)", f.Env, strings.Join(names, ", "))
}

func (f consoleFlags) project() (string, error) {
	lk, err := lockfile.Load(f.LockPath)
	if err != nil {
		return "", fmt.Errorf("no lock at %s — run this from the project root: %w", f.LockPath, err)
	}
	if lk.ProjectID == "" {
		return "", fmt.Errorf("%s names no project — register it with the console first (`w17ctl init`)", f.LockPath)
	}
	return lk.ProjectID, nil
}

// SetCmd is `w17ctl secrets set --env E SERVICE KEY…`: each value asked for
// without echo, or dotenv lines from stdin when no KEY is named. With --plain
// they are environment variables, which may also be given as KEY=value. With
// --dir, every <service>.env of a directory goes in one write: a write code
// is one command, and an environment is several services.
type SetCmd struct {
	consoleFlags
	Plain      bool     `name:"plain" help:"Write environment VARIABLES (shown back in the console: a domain, a port), not secrets. Only these may be given as KEY=value."`
	AllowEmpty bool     `name:"allow-empty" help:"Accept an empty value (refused otherwise: it is how a mistyped pipe blanks a production value)."`
	Dir        string   `name:"dir" placeholder:"DIR" help:"Write every DIR/<service>.env (dotenv lines) in one write, under one code — what secrets fetch writes, or a whole environment moved from elsewhere. Merges: a key the files leave out keeps its value. Takes no SERVICE or KEY."`
	Store      string   `name:"store" placeholder:"NAME" help:"Write a store's one value (its W17_STORE_<NAME>_DSN) to every service that opens the store, as the stack's deploy/<env>/services/*/.env.example markers name them — asked for without echo, or one W17_STORE_<NAME>_DSN=… dotenv line on stdin. Every service of a store must name the same place (only the credentials in it may differ: set a narrower one for a single service, such as a scheduled job's, with SERVICE KEY); a deploy refuses a split store. Takes no SERVICE or KEY."`
	Global     bool     `name:"global" help:"Write GLOBAL values of the environment (stored as _global): every service whose .env.example declares the key gets it, unless it holds a value of its own. Takes KEY… and no SERVICE."`
	Service    string   `arg:"" optional:"" help:"The stack service the values are for (its <service>.env on the target)."`
	Keys       []string `arg:"" optional:"" help:"The env var names, each asked for without echo (or KEY=value with --plain). None: dotenv lines KEY=value from stdin, which set only those keys (the service's other keys stay)."`
}

// maxSecretValue is the console's bound on a value (SetSecretReq.value).
const maxSecretValue = 64 * 1024

func (c *SetCmd) Run() error {
	if c.Global {
		if c.Store != "" || c.Dir != "" {
			return fmt.Errorf("secrets set: --global writes keys of _global — no --store or --dir")
		}
		if c.Service != "" {
			c.Keys = append([]string{c.Service}, c.Keys...)
		}
		c.Service = GlobalService
	}
	if c.Store != "" && (c.Service != "" || len(c.Keys) > 0) {
		return fmt.Errorf("secrets set: --store writes to every service that opens the store — name no SERVICE or KEY (its key is %s)", storeEnvKey(c.Store))
	}
	if c.Store != "" && c.Dir != "" {
		return fmt.Errorf("secrets set: --store and --dir are two ways to name the services — pass one")
	}
	if c.Store != "" && c.Plain {
		// A store's value carries its credentials in the URL
		// (s3://key:secret@…, redis://:password@…), and a plain variable is
		// shown back on the console: a store is always a secret.
		return fmt.Errorf("secrets set: --store takes no --plain — a store's value carries its credentials in the URL (s3://key:secret@…, redis://:password@…), so it is always set as a secret; a path-only file:// value is set as one too")
	}
	project, err := c.project()
	if err != nil {
		return fmt.Errorf("secrets set: %w", err)
	}
	if err := c.checkEnvironment(); err != nil {
		return fmt.Errorf("secrets set: %w", err)
	}
	stdinTTY := term.IsTerminal(int(os.Stdin.Fd()))
	var values []envValue
	what := c.Service
	switch {
	case c.Dir != "" && (c.Service != "" || len(c.Keys) > 0):
		return fmt.Errorf("secrets set: --dir takes the services from its <service>.env files — name no SERVICE or KEY")
	case c.Store != "":
		var services []string
		values, services, err = c.gatherStore(stdinTTY)
		what = "store " + c.Store + " (" + strings.Join(services, ", ") + ")"
	case c.Dir != "":
		var services []string
		values, services, err = gatherDir(c.Dir, c.Plain, c.AllowEmpty)
		what = strings.Join(services, ", ")
	case c.Service == "":
		return fmt.Errorf("secrets set: name the SERVICE the values are for, or pass --dir")
	default:
		values, err = gatherValues(c.Service, c.Keys, c.Plain, c.AllowEmpty, os.Stdin, stdinTTY, promptHidden(os.Stdin))
	}
	if err != nil {
		return fmt.Errorf("secrets set: %w", err)
	}
	if err := writeProblems(values); err != nil {
		return fmt.Errorf("secrets set: %w", err)
	}
	var n int
	if c.Plain {
		// Variables need no write code: the project's access is enough.
		n, err = c.plainWrite(project, values, stdinTTY)
	} else {
		n, err = c.sealedWrite(project, values, stdinTTY)
	}
	if err != nil {
		return fmt.Errorf("secrets set: %w", err)
	}
	kind := "secret"
	if c.Plain {
		kind = "variable"
	}
	fmt.Fprintf(core.Stdout, "set %d %s(s) of %s in %s\n", n, kind, what, c.Env)
	if c.Store == "" {
		for _, w := range c.storeWarnings(values) {
			fmt.Fprintf(core.Stderr, "secrets set: warning: %s\n", w)
		}
	}
	return nil
}

// writeProblems refuses a write whose values the env file could not carry or
// whose key's reader would refuse them: the checks every deploy's fetch runs
// on a value whatever its type (checkValue), here before anything reaches the
// console. A value's type is its marker's, held to it by the fetch. An empty
// value is not checked. No value is repeated in what it returns.
func writeProblems(values []envValue) error {
	var problems []string
	for _, v := range values {
		if p := checkValue(v.key, v.value); p != "" {
			problems = append(problems, fmt.Sprintf("%s: %s %s", v.service, v.key, p))
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return fmt.Errorf("nothing written — the service could not use these values:\n  %s", strings.Join(problems, "\n  "))
	}
	return nil
}

// servicesDir is the stack this commit renders for the environment — the
// .env.example files secrets list --check and secrets fetch read.
func (f consoleFlags) servicesDir() (string, error) {
	abs, err := filepath.Abs(f.LockPath)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(filepath.Dir(abs)), "deploy", f.Env, "services"), nil
}

// gatherStore is --store's value: the one value of the store, read as a
// single key is (without echo on a terminal, a dotenv line on stdin
// otherwise), for every service whose .env.example marks the store.
func (c *SetCmd) gatherStore(stdinTTY bool) ([]envValue, []string, error) {
	dir, err := c.servicesDir()
	if err != nil {
		return nil, nil, err
	}
	stores, err := readStores(dir)
	if err != nil {
		return nil, nil, err
	}
	// Refused before a value is asked for: a typo costs no typing.
	if _, _, err := storeFanOut(stores, c.Store, "", c.Plain); err != nil {
		return nil, nil, fmt.Errorf("%w — the stack is %s (`w17ctl codegen` and `w17ctl infra` render it)", err, dir)
	}
	v, err := readStoreValue(c.Store, c.Plain, c.AllowEmpty, os.Stdin, stdinTTY, promptHidden(os.Stdin))
	if err != nil {
		return nil, nil, err
	}
	return storeFanOut(stores, c.Store, v, c.Plain)
}

// readStoreValue reads a store's one value the way secrets set reads a named
// key: asked for without echo on a terminal, or a dotenv line on stdin —
// which must be the store's key alone.
func readStoreValue(name string, plain, allowEmpty bool, stdin io.Reader, stdinTTY bool, ask func(label string) (string, error)) (string, error) {
	key := storeEnvKey(name)
	label := "store " + name
	var keys []string
	if stdinTTY {
		keys = []string{key}
	}
	vs, err := gatherValues(label, keys, plain, allowEmpty, stdin, stdinTTY, ask)
	if err != nil {
		return "", err
	}
	if len(vs) != 1 || vs[0].key != key {
		var got []string
		for _, v := range vs {
			got = append(got, v.key)
		}
		return "", fmt.Errorf("--store %s takes one line on stdin, %s=…; stdin holds %s", name, key, strings.Join(got, ", "))
	}
	return vs[0].value, nil
}

// storeWarnings are storeKeyWarnings for this write; with no rendered stack
// to read the markers from, a store's key is still said to need the same
// value on every service of the store.
func (c *SetCmd) storeWarnings(values []envValue) []string {
	hasStoreKey := false
	for _, v := range values {
		if strings.HasPrefix(v.key, "W17_STORE_") {
			hasStoreKey = true
		}
	}
	if !hasStoreKey {
		return nil
	}
	var stores serviceStores
	if dir, err := c.servicesDir(); err == nil {
		stores, _ = readStores(dir)
	}
	if len(stores) == 0 {
		return []string{"a W17_STORE_* key is a store's variable: every service that opens the store must name the same place (only the credentials in it may differ), or the deploy refuses the split store — `w17ctl secrets set --env " + c.Env + " --store <name>` writes it to all of them"}
	}
	return storeKeyWarnings(c.Env, stores, values)
}

// gatherDir reads every <service>.env of dir as dotenv lines, the service
// named by the file. A name that is no service name is refused, not skipped:
// a value meant for it would silently stay unset.
func gatherDir(dir string, plain, allowEmpty bool) ([]envValue, []string, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.env"))
	if err != nil {
		return nil, nil, err
	}
	if len(files) == 0 {
		return nil, nil, fmt.Errorf("%s holds no <service>.env", dir)
	}
	sort.Strings(files)
	var out []envValue
	var services []string
	for _, f := range files {
		svc := strings.TrimSuffix(filepath.Base(f), ".env")
		if !reServiceName.MatchString(svc) {
			return nil, nil, fmt.Errorf("%s: %q is no service name", f, svc)
		}
		in, err := os.Open(f) // #nosec G304 -- the operator's own directory
		if err != nil {
			return nil, nil, err
		}
		vs, err := gatherValues(svc, nil, plain, allowEmpty, in, false, nil)
		_ = in.Close()
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", f, err)
		}
		out = append(out, vs...)
		services = append(services, svc)
	}
	return out, services, nil
}

// envValue is one value to write: its address and, with --plain, its kind.
type envValue struct {
	service, key, value string
	plain               bool
}

// gatherValues collects what one command writes. Named keys are asked for one
// by one (a terminal is needed; a secret is never echoed), KEY=value is taken
// only for a variable — an argument lands in the shell's history and, while
// the command runs, in every local user's `ps` — and with no key named the
// values are dotenv lines on stdin.
func gatherValues(service string, keys []string, plain, allowEmpty bool, stdin io.Reader, stdinTTY bool, ask func(label string) (string, error)) ([]envValue, error) {
	var out []envValue
	seen := map[string]bool{}
	add := func(key, value string) error {
		if seen[key] {
			return fmt.Errorf("%s is named twice", key)
		}
		seen[key] = true
		if value == "" && !allowEmpty {
			return fmt.Errorf("the value of %s is empty — pass --allow-empty to set it empty on purpose", key)
		}
		if len(value) > maxSecretValue {
			return fmt.Errorf("the value of %s is longer than %d bytes — an env value, not a file", key, maxSecretValue)
		}
		out = append(out, envValue{service: service, key: key, value: value, plain: plain})
		return nil
	}
	if len(keys) == 0 {
		if stdinTTY {
			return nil, fmt.Errorf("name the keys (`w17ctl secrets set --env E %s KEY …`), or pipe dotenv lines KEY=value on stdin", service)
		}
		raw, err := io.ReadAll(io.LimitReader(stdin, 4<<20))
		if err != nil {
			return nil, fmt.Errorf("reading stdin: %w", err)
		}
		lines, err := sopsenv.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("stdin: %w", err)
		}
		for _, l := range lines {
			if l.Comment {
				continue
			}
			if err := add(l.Key, envUnquote(l.Value)); err != nil {
				return nil, err
			}
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("stdin holds no KEY=value line")
		}
		return out, nil
	}
	for _, k := range keys {
		if key, value, ok := strings.Cut(k, "="); ok {
			if !plain {
				return nil, fmt.Errorf("%s=… gives a secret as an argument, which lands in the shell's history and in `ps` — name the key alone and type the value when asked, pipe dotenv lines on stdin, or pass --plain for a variable that is not secret", key)
			}
			if err := add(key, value); err != nil {
				return nil, err
			}
			continue
		}
		if !stdinTTY {
			return nil, fmt.Errorf("%s has no value: with no terminal, pipe the values as dotenv lines on stdin and name no keys (`printf '%s=…\\n' | w17ctl secrets set --env <env> %s`) — that sets only the keys on stdin, the service's other keys stay", k, k, service)
		}
		v, err := ask(service + "/" + k)
		if err != nil {
			return nil, err
		}
		if err := add(k, v); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// promptHidden asks for one value on the terminal, without echo.
func promptHidden(in *os.File) func(label string) (string, error) {
	return func(label string) (string, error) {
		fmt.Fprintf(os.Stderr, "%s (not echoed): ", label)
		raw, err := term.ReadPassword(int(in.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", fmt.Errorf("reading %s: %w", label, err)
		}
		return strings.TrimSuffix(string(raw), "\r"), nil
	}
}

// writeCode is the write grant's code: W17_SECRETS_CODE, for an agent with no
// terminal, or asked for on the terminal — /dev/tty when stdin carried the
// values.
func writeCode(env string, stdinTTY bool) (string, error) {
	return grantCode(env, stdinTTY, "Write code (the console: the project's page → %s → Write from the command line → Create write code): ")
}

// grantCode asks for a grant's code with prompt (one %s: the environment).
func grantCode(env string, stdinTTY bool, prompt string) (string, error) {
	if c := strings.TrimSpace(os.Getenv("W17_SECRETS_CODE")); c != "" {
		return c, nil
	}
	in := os.Stdin
	if !stdinTTY {
		tty, err := os.Open("/dev/tty")
		if err != nil {
			return "", fmt.Errorf("no terminal to ask for the code on — set W17_SECRETS_CODE")
		}
		defer func() { _ = tty.Close() }()
		in = tty
	}
	fmt.Fprintf(os.Stderr, prompt, env)
	raw, err := term.ReadPassword(int(in.Fd()))
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", fmt.Errorf("reading the code: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
}

// sealedWrite trades the code for the write grant's public key, seals every
// value to it for its own address and sends them in one call, which ends the
// grant.
func (f consoleFlags) sealedWrite(project string, values []envValue, stdinTTY bool) (int, error) {
	code, err := writeCode(f.Env, stdinTTY)
	if err != nil {
		return 0, err
	}
	sc, err := storageclient.DialStorageFn(f.Console)
	if err != nil {
		return 0, err
	}
	defer sc.Close()
	ctx, cancel := core.ClientCtx()
	defer cancel()
	return sealAndSend(ctx, sc.ES, project, f.Env, code, values)
}

// plainWrite sets environment variables under the caller's project access,
// with no write code (EnvironmentSecrets.SetPlainValues). A console from
// before that method answers Unimplemented; then the variables go the sealed
// way, under a write code, as they always did.
func (f consoleFlags) plainWrite(project string, values []envValue, stdinTTY bool) (int, error) {
	sc, err := storageclient.DialStorageFn(f.Console)
	if err != nil {
		return 0, err
	}
	defer sc.Close()
	ctx, cancel := core.ClientCtx()
	defer cancel()
	n, err := sendPlain(ctx, sc.ES, project, f.Env, values)
	if status.Code(err) == codes.Unimplemented {
		return f.sealedWrite(project, values, stdinTTY)
	}
	return n, err
}

// sendPlain is plainWrite past the dial: the half a test drives.
func sendPlain(ctx context.Context, es consolerpcpb.EnvironmentSecretsClient, project, env string, values []envValue) (int, error) {
	req := &secretspb.SetPlainValuesReq{ProjectId: project, Environment: env}
	for _, v := range values {
		req.Values = append(req.Values, &secretspb.PlainValue{Service: v.service, Key: v.key, Value: v.value})
	}
	resp, err := es.SetPlainValues(ctx, req)
	if err != nil {
		return 0, err
	}
	return int(resp.GetCount()), nil
}

// sealAndSend is sealedWrite past the dial: the half a test drives.
func sealAndSend(ctx context.Context, es consolerpcpb.EnvironmentSecretsClient, project, env, code string, values []envValue) (int, error) {
	grant, err := es.OpenSecretWriteGrant(ctx, &secretspb.OpenSecretWriteGrantReq{ProjectId: project, Environment: env, Code: code})
	if err != nil {
		return 0, err
	}
	pub, err := base64.StdEncoding.DecodeString(grant.GetPublicKey())
	if err != nil {
		return 0, fmt.Errorf("the console answered an unreadable public key")
	}
	req := &secretspb.SetSealedSecretsReq{ProjectId: project, Environment: env, GrantId: grant.GetGrantId(), Code: code}
	for _, v := range values {
		sealed, err := secretseal.Seal(pub, grant.GetGrantId(), v.service, v.key, []byte(v.value))
		if err != nil {
			return 0, err
		}
		req.Values = append(req.Values, &secretspb.SealedSecret{Service: v.service, Key: v.key, Sealed: base64.StdEncoding.EncodeToString(sealed), Plain: v.plain})
	}
	out, err := es.SetSealedSecrets(ctx, req)
	if err != nil {
		return 0, err
	}
	return int(out.GetCount()), nil
}

// UnsetCmd is `w17ctl secrets unset --env E SERVICE KEY`.
type UnsetCmd struct {
	consoleFlags
	Global  bool   `name:"global" help:"Remove a GLOBAL value (_global): unset --global KEY."`
	Service string `arg:"" help:"The stack service (with --global: the key)."`
	Key     string `arg:"" optional:"" help:"The env var name."`
}

func (c *UnsetCmd) Run() error {
	if c.Global {
		if c.Key != "" {
			return fmt.Errorf("secrets unset: --global takes the key alone (unset --global KEY)")
		}
		c.Service, c.Key = GlobalService, c.Service
	}
	if c.Key == "" {
		return fmt.Errorf("secrets unset: give SERVICE KEY (or --global KEY)")
	}
	project, err := c.project()
	if err != nil {
		return fmt.Errorf("secrets unset: %w", err)
	}
	sc, err := storageclient.DialStorageFn(c.Console)
	if err != nil {
		return err
	}
	defer sc.Close()
	ctx, cancel := core.ClientCtx()
	defer cancel()
	if _, err := sc.ES.UnsetSecret(ctx, &secretspb.UnsetSecretReq{ProjectId: project, Environment: c.Env, Service: c.Service, Key: c.Key}); err != nil {
		return fmt.Errorf("secrets unset: %w", err)
	}
	fmt.Fprintf(core.Stdout, "unset %s/%s in %s\n", c.Service, c.Key, c.Env)
	return nil
}

// ListCmd is `w17ctl secrets list --env E`: the keys set, never the values.
type ListCmd struct {
	consoleFlags
	Check bool `name:"check" help:"Compare the keys with the stack this commit renders (deploy/<env>/services/*/.env.example), reading no value: a declared key not set fails the command; empty values and keys the stack does not declare are named. The console holds the values themselves to the deploy's checks (a URL that does not parse, an S3 store with no key, placeholders, passwords that must agree) and answers only the problems, so a bad value fails here too. Needs no read code."`
}

// Run lists the environment's keys with no read code: an environment
// variable with its value, a secret as `set` or `empty` — whether a value is
// empty is stored with it, so nothing is decrypted for it. What an agent asks
// a read code for ("is it set yet?") is answered here, and no secret value
// passes through its context.
func (c *ListCmd) Run() error {
	project, err := c.project()
	if err != nil {
		return fmt.Errorf("secrets list: %w", err)
	}
	sc, err := storageclient.DialStorageFn(c.Console)
	if err != nil {
		return err
	}
	defer sc.Close()
	ctx, cancel := core.ClientCtx()
	defer cancel()
	resp, err := sc.ES.ListSecretKeys(ctx, &secretspb.ListSecretKeysReq{ProjectId: project, Environment: c.Env, Check: c.Check})
	if err != nil {
		return fmt.Errorf("secrets list: %w", err)
	}
	if c.Check {
		return c.check(resp.GetKeys(), resp.GetProblems())
	}
	if len(resp.GetKeys()) == 0 {
		fmt.Fprintf(core.Stdout, "no values set in %s\n", c.Env)
		return nil
	}
	for _, k := range resp.GetKeys() {
		at := ""
		if t := k.GetUpdatedAt(); t != nil {
			at = t.AsTime().UTC().Format("2006-01-02 15:04 UTC")
		}
		fmt.Fprintf(core.Stdout, "%s/%s\t%s\t%s\n", k.GetService(), k.GetKey(), listedState(k), at)
	}
	return nil
}

// listedState is what a listing says of one value: a secret is `secret set`
// or `secret empty`, never its value; an environment variable shows its value
// (it is not secret — that is what --plain declared).
func listedState(k *secretspb.SecretKey) string {
	switch {
	case k.GetPlain() && k.GetEmpty():
		return "variable empty"
	case k.GetPlain():
		return "variable =" + k.GetValue()
	case k.GetEmpty():
		return "secret empty"
	default:
		return "secret set"
	}
}

// check: problems are the console's verdict on the values themselves (it
// reads them; this command reads none) — a console before it answers none.
func (c *ListCmd) check(keys []*secretspb.SecretKey, problems []string) error {
	abs, err := filepath.Abs(c.LockPath)
	if err != nil {
		return err
	}
	servicesDir := filepath.Join(filepath.Dir(filepath.Dir(abs)), "deploy", c.Env, "services")
	expected, err := expectedKeys(servicesDir)
	if err != nil {
		return fmt.Errorf("secrets list: %w", err)
	}
	set, err := deploySetKeys(servicesDir)
	if err != nil {
		return fmt.Errorf("secrets list: %w", err)
	}
	// The store markers as the deploy's fetch reads them: a file the fetch
	// would refuse fails here, before a deploy gets that far.
	if _, err := readStores(servicesDir); err != nil {
		return fmt.Errorf("secrets list: %w", err)
	}
	renamed, err := renamedKeys(servicesDir)
	if err != nil {
		return fmt.Errorf("secrets list: %w", err)
	}
	// A global value counts as set for every service that declares its key
	// and holds none of its own.
	keys, unusedGlobals := keysWithGlobals(keys, expected)
	for _, k := range unusedGlobals {
		fmt.Fprintf(core.Stdout, "the global value %s of %s is declared by no service of the stack — delivered to none\n", k, c.Env)
	}
	r := checkKeys(c.Env, expected, set, renamed, keys)
	for _, n := range r.notes {
		fmt.Fprintf(core.Stdout, "%s\n", n)
	}
	caches, err := readPageCaches(servicesDir)
	if err != nil {
		return fmt.Errorf("secrets list: %w", err)
	}
	held := map[string]bool{}
	for _, k := range keys {
		held[k.GetService()+"/"+k.GetKey()] = !k.GetEmpty()
	}
	for _, n := range pageCacheNotes(c.Env, caches, func(svc, key string) bool { return held[svc+"/"+key] }) {
		fmt.Fprintf(core.Stdout, "%s\n", n.Text)
	}
	types, err := readTypeMarkers(servicesDir)
	if err != nil {
		return fmt.Errorf("secrets list: %w", err)
	}
	plain := map[string]string{}
	for _, k := range keys {
		if k.GetPlain() && !k.GetEmpty() {
			plain[k.GetService()+"/"+k.GetKey()] = k.GetValue()
		}
	}
	known := func(svc, key string) (string, bool) {
		v, ok := plain[svc+"/"+key]
		return v, ok
	}
	wrong := typeProblems(c.Env, types, known)
	files, err := fileValues(servicesDir)
	if err != nil {
		return fmt.Errorf("secrets list: %w", err)
	}
	names, err := composeNames(servicesDir)
	if err != nil {
		return fmt.Errorf("secrets list: %w", err)
	}
	for _, n := range serviceNotes(c.Env, types, files, names, set, known) {
		fmt.Fprintf(core.Stdout, "%s\n", n)
	}
	if len(r.missing) > 0 || len(wrong) > 0 || len(problems) > 0 {
		var parts []string
		if len(problems) > 0 {
			parts = append(parts, fmt.Sprintf("%d value(s) of %s that would not work, as the console checked them (fix with secrets set):\n  %s", len(problems), c.Env, strings.Join(problems, "\n  ")))
		}
		if len(r.missing) > 0 {
			parts = append(parts, fmt.Sprintf("%d declared key(s) of %s not set:\n  %s", len(r.missing), c.Env, strings.Join(r.missing, "\n  ")))
		}
		if len(wrong) > 0 {
			parts = append(parts, fmt.Sprintf("%d value(s) of %s the binary would refuse at boot:\n  %s", len(wrong), c.Env, strings.Join(wrong, "\n  ")))
		}
		return fmt.Errorf("secrets list: %s", strings.Join(parts, "\n"))
	}
	fmt.Fprintf(core.Stdout, "secrets list: every key the stack declares is set in %s (%d empty)\n", c.Env, r.empty)
	return nil
}

// keyCheck is checkKeys' answer: the declared keys not set (what fails a
// deploy), and lines that name the rest — empty values, keys the stack does
// not declare, keys the deploy sets itself.
type keyCheck struct {
	missing []string
	notes   []string
	empty   int
}

// checkKeys compares the console's keys with the stack's declared ones the
// way buildDeployEnvWith does, from keys alone. A key held under an old name
// of a shared variable (renamed[svc][old] = new, renamedKeys) stands for the
// new one, as the fetch delivers it.
func checkKeys(env string, expected map[string][]string, deploySet map[string]map[string]bool, renamed map[string]map[string]string, keys []*secretspb.SecretKey) keyCheck {
	have := map[string]*secretspb.SecretKey{}
	for _, k := range keys {
		have[k.GetService()+"/"+k.GetKey()] = k
	}
	oldOf := func(svc, k string) (string, *secretspb.SecretKey) {
		olds := make([]string, 0, len(renamed[svc]))
		for old, nk := range renamed[svc] {
			if nk == k {
				olds = append(olds, old)
			}
		}
		sort.Strings(olds)
		for _, old := range olds {
			if got := have[svc+"/"+old]; got != nil {
				return old, got
			}
		}
		return "", nil
	}
	viaOld := map[string]bool{}
	var r keyCheck
	services := make([]string, 0, len(expected))
	for svc := range expected {
		services = append(services, svc)
	}
	sort.Strings(services)
	for _, svc := range services {
		for _, k := range expected[svc] {
			got := have[svc+"/"+k]
			if got == nil {
				if old, held := oldOf(svc, k); held != nil {
					viaOld[svc+"/"+old] = true
					r.notes = append(r.notes, fmt.Sprintf("%s/%s is delivered as %s, its new name — set it under that name (`w17ctl secrets set --env %s %s %s`)", svc, old, k, env, svc, k))
					got = held
				}
			}
			switch {
			case got == nil:
				r.missing = append(r.missing, fmt.Sprintf("%s/%s (`w17ctl secrets set --env %s %s %s`)", svc, k, env, svc, k))
			case got.GetEmpty():
				r.empty++
				r.notes = append(r.notes, fmt.Sprintf("%s/%s is empty", svc, k))
			}
		}
	}
	declared := map[string]bool{}
	for svc, ks := range expected {
		for _, k := range ks {
			declared[svc+"/"+k] = true
		}
	}
	for _, k := range keys {
		addr := k.GetService() + "/" + k.GetKey()
		switch {
		case viaOld[addr]:
		case deploySet[k.GetService()][k.GetKey()]:
			r.notes = append(r.notes, addr+" is set on the console, and the deploy sets it itself — the console's value is not used")
		case !declared[addr]:
			r.notes = append(r.notes, addr+" is set on the console and the stack does not declare it — a deploy leaves it out")
		}
	}
	return r
}

// envUnquote is a dotenv line's value as the server's bash reads it: one pair
// of surrounding double quotes is syntax, not part of the value (valueProblem
// allows nothing else).
func envUnquote(v string) string {
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		return v[1 : len(v)-1]
	}
	return v
}

// EnvQuote is how a value from the console is written into a target's
// <service>.env: wrapped in "…" when the server's bash would otherwise split
// or interpret it — the rule the infra generator writes its own values by
// (swarm quoteEnv). The console refused at SetSecret every value no quoting
// can carry ($, backtick, ", a line break).
func EnvQuote(v string) string {
	if v == "" || !strings.ContainsAny(v, " &;|<>()#'\t~") {
		return v
	}
	return `"` + v + `"`
}

// EnvFile renders one service's values as its <service>.env, in key order.
func EnvFile(values []*secretspb.SecretValue) []byte {
	var b strings.Builder
	sorted := append([]*secretspb.SecretValue(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].GetKey() < sorted[j].GetKey() })
	for _, v := range sorted {
		b.WriteString(v.GetKey() + "=" + EnvQuote(v.GetValue()) + "\n")
	}
	return []byte(b.String())
}
