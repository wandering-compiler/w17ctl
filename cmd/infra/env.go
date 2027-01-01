package infra

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wandering-compiler/w17ctl/internal/core"
	"github.com/wandering-compiler/w17ctl/internal/storageclient"
	reviewpb "github.com/wandering-compiler/sdk/go/pb/consoleapi/review"
	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
)

// EnvCmd is `w17ctl infra env`: an environment as a whole — its entry in
// w17/infra.yaml (target, domain, branch, stack) and the console's
// environment of the same name: an environment is a tier, which may share its
// server with other tiers, each with its own stack and database.
type EnvCmd struct {
	Add    EnvAddCmd    `cmd:"" help:"Add an environment as a whole: w17/infra.yaml's entry (its server or target, its domain <name>.<domain>, its branch, its own stack name <project>-<name> and database) and the console's environment of the same name (dev mode, unless --mode prod or the name is prod/production), listed in the console from then on. An environment removed earlier comes back with its values. Secrets start empty otherwise: the command lists what to set. --like copies another environment's edge and e-mail."`
	Remove EnvRemoveCmd `cmd:"" help:"Remove an environment: its entry in w17/infra.yaml (and its target, when no other environment uses it) and the console's environment, which is archived — listed nowhere, its values kept and fetched by no deploy until the environment is added again (--keep-console leaves it). --on-server first takes its stack off the server — its services, its hosts on the server's edge, its networks and firewall chain; other environments there keep running — and keeps its data unless --purge."`
}

// EnvAddCmd is `w17ctl infra env add`.
type EnvAddCmd struct {
	Name    string `arg:"" name:"name" help:"The environment's name: lower-case letters, digits and dashes (orange, test, staging)."`
	Like    string `name:"like" placeholder:"ENV" help:"The environment to take the target, edge, e-mail and domain from. Optional when only one exists."`
	Server  string `name:"server" placeholder:"USER@HOST" help:"Run it on this server: a new swarm target of the environment's name. Without it the environment shares --target (or --like's target)."`
	Target  string `name:"target" placeholder:"TARGET" help:"Run it on this declared target (a server already running other environments is fine: the edge belongs to the server)."`
	Domain  string `name:"domain" placeholder:"DOMAIN" help:"The environment's domain. Default <name>.<--like's domain>: api.<name>.example.com and so on."`
	Branch  string `name:"branch" placeholder:"BRANCH" help:"The branch it deploys from (deploy_branch). Several environments may share one. Empty = by its name (production for prod/production, any branch otherwise); * = any."`
	Stack   string `name:"stack" placeholder:"NAME" help:"Its stack name on the server (swarm). Default <project>-<name>, unique on a shared server."`
	Mode    string `name:"mode" placeholder:"dev|prod" help:"The console environment's mode: dev (breaking changes warned) or prod (blocked). Default dev, prod for prod/production."`
	Project string `name:"project" placeholder:"ID" env:"W17_PROJECT_ID" help:"Project id for the console environment. Empty = the lock's."`
	fileFlags
}

var envName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)

func (c *EnvAddCmd) Run() error {
	const op = "infra env add"
	if !envName.MatchString(c.Name) {
		return fmt.Errorf("%s: %q is not an environment name (lower-case letters, digits and dashes, starting with a letter)", op, c.Name)
	}
	if c.Server != "" && c.Target != "" {
		return fmt.Errorf("%s: --server makes a new target; --target names an existing one — pass one", op)
	}
	mode := c.Mode
	if mode == "" {
		mode = "dev"
		if c.Name == "prod" || c.Name == "production" {
			mode = "prod"
		}
	}
	if mode != "dev" && mode != "prod" {
		return fmt.Errorf("%s: --mode %q: dev or prod", op, c.Mode)
	}
	var kind string
	_, err := core.EditInfraOnDisk(op, c.Console, c.LockPath, func(view *codegenpb.LockView) (*codegenpb.LockEditIntent, error) {
		set, k, err := c.values(view)
		if err != nil {
			return nil, err
		}
		kind = k
		return &codegenpb.LockEditIntent{Intent: &codegenpb.LockEditIntent_EditInfra{
			EditInfra: &codegenpb.EditInfraIntent{Set: set},
		}}, nil
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(core.Stdout, "%s: environment %s added to %s\n", op, c.Name, core.InfraPath(c.LockPath))
	switch existed, err := createConsoleEnvFn(c.Console, c.Project, c.Name, mode); {
	case err != nil:
		fmt.Fprintf(core.Stdout, "%s: the console environment was not created (%v) — `w17ctl env add --name %s --mode %s`\n", op, err, c.Name, mode)
	case existed:
		fmt.Fprintf(core.Stdout, "%s: the console has environment %s already (its mode as it was — `w17ctl env set-mode` changes it)\n", op, c.Name)
	default:
		// A new one, or one removed earlier and brought back: either way
		// the console lists it now, in this mode, with whatever values it
		// held.
		fmt.Fprintf(core.Stdout, "%s: console environment %s (%s mode), listed on the project's page\n", op, c.Name, mode)
	}
	fmt.Fprintf(core.Stdout, "next:\n  w17ctl codegen                          # renders deploy/%s and its workflow\n", c.Name)
	if kind == "swarm" {
		fmt.Fprintf(core.Stdout, "  w17ctl infra setup --env %s            # prepares its server (once per server)\n", c.Name)
	}
	if kind == "azure-containerapps" {
		fmt.Fprintf(core.Stdout, "  w17ctl infra setup --env %s            # bootstrap, GitHub environment, deploy bot's token (after its values)\n", c.Name)
	}
	fmt.Fprintf(core.Stdout, "  w17ctl secrets list --env %s --check   # its values start empty: what each service needs\n", c.Name)
	fmt.Fprintf(core.Stdout, "  w17ctl secrets set --env %s …          # then deploy\n", c.Name)
	return nil
}

// values are the infra.yaml paths the environment is written with, and its
// target's kind.
func (c *EnvAddCmd) values(view *codegenpb.LockView) ([]*codegenpb.InfraValue, string, error) {
	infra := view.GetInfra()
	var like *codegenpb.LockInfraEnvironment
	for _, e := range infra.GetEnvironments() {
		if e.GetName() == c.Name {
			return nil, "", fmt.Errorf("environment %s exists already — `w17ctl infra show`", c.Name)
		}
		if e.GetName() == c.Like {
			like = e
		}
	}
	switch {
	case c.Like != "" && like == nil:
		return nil, "", fmt.Errorf("--like %s: no such environment (declared: %s)", c.Like, envNames(infra))
	case c.Like == "" && len(infra.GetEnvironments()) == 1:
		like = infra.GetEnvironments()[0]
	case c.Like == "" && len(infra.GetEnvironments()) > 1 && (c.Target == "" && c.Server == "" || c.Domain == ""):
		return nil, "", fmt.Errorf("several environments are declared (%s): name the one to take settings from with --like, or pass --target/--server and --domain", envNames(infra))
	}
	var set []*codegenpb.InfraValue
	target, kind := c.Target, ""
	switch {
	case c.Server != "":
		target, kind = c.Name, "swarm"
		set = append(set, &codegenpb.InfraValue{Path: "targets." + c.Name, Value: fmt.Sprintf("{kind: swarm, swarm: {ssh: %s}}", strconv.Quote(c.Server))})
	case target == "" && like != nil:
		target, kind = like.GetTarget(), like.GetTargetKind()
	case target != "":
		for _, e := range infra.GetEnvironments() {
			if e.GetTarget() == target {
				kind = e.GetTargetKind()
			}
		}
	}
	if target == "" {
		return nil, "", errors.New("no target: pass --server USER@HOST, --target NAME or --like ENV")
	}
	domain := c.Domain
	if domain == "" {
		if like == nil || like.GetDomain() == "" {
			return nil, "", errors.New("no domain to derive the environment's from: pass --domain")
		}
		domain = c.Name + "." + like.GetDomain()
	}
	fields := []string{"target: " + strconv.Quote(target), "domain: " + strconv.Quote(domain)}
	if c.Branch != "" {
		fields = append(fields, "deploy_branch: "+strconv.Quote(c.Branch))
	}
	if kind == "swarm" || kind == "" {
		stack := c.Stack
		if stack == "" {
			stack = stackOf(view.GetProject(), c.Name)
		}
		swarm := []string{"stack: " + strconv.Quote(stack)}
		if like != nil && like.GetEdge() != "" {
			swarm = append(swarm, "edge: "+strconv.Quote(like.GetEdge()))
		}
		if like != nil && like.GetAcmeEmail() != "" {
			swarm = append(swarm, "acme_email: "+strconv.Quote(like.GetAcmeEmail()))
		}
		fields = append(fields, "swarm: {"+strings.Join(swarm, ", ")+"}")
	}
	set = append(set, &codegenpb.InfraValue{Path: "environments." + c.Name, Value: "{" + strings.Join(fields, ", ") + "}"})
	return set, kind, nil
}

// stackOf is the default stack name of a project's environment:
// <project>-<env>, lower-cased to the stack name's alphabet and at most 40
// characters.
func stackOf(project, env string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(project) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	p := strings.Trim(b.String(), "-")
	if p == "" || p[0] < 'a' || p[0] > 'z' {
		p = "w17" + p
	}
	if max := 40 - len(env) - 1; len(p) > max {
		p = strings.TrimRight(p[:max], "-")
	}
	return p + "-" + env
}

// createConsoleEnvFn creates the console's environment; the tests replace it.
var createConsoleEnvFn = createConsoleEnv

// createConsoleEnv creates the console's environment, or brings back one
// removed earlier (the console's Create clears its archive stamp and keeps
// its values). existed: a live environment of the name was there already —
// left as it was. A console from before 0.3's archive answers that with
// AlreadyExists, a later one with NotFound (its UPSERT changed no row).
func createConsoleEnv(console, project, name, mode string) (existed bool, err error) {
	id, err := storageclient.ResolveProjectID(project)
	if err != nil {
		return false, err
	}
	sc, err := storageclient.DialStorageFn(console)
	if err != nil {
		return false, err
	}
	defer sc.Close()
	m := reviewpb.Environment_DEV
	if mode == "prod" {
		m = reviewpb.Environment_PROD
	}
	ctx, cancel := core.ClientCtx()
	defer cancel()
	_, err = sc.EM.Create(ctx, &reviewpb.CreateEnvReq{ProjectId: id, Name: name, Mode: m})
	if c := status.Code(err); c == codes.AlreadyExists || c == codes.NotFound {
		return true, nil
	}
	return false, err
}

// removeConsoleEnvFn archives the console's environment; the tests replace it.
var removeConsoleEnvFn = removeConsoleEnv

func removeConsoleEnv(console, project, name string) (removed bool, err error) {
	id, err := storageclient.ResolveProjectID(project)
	if err != nil {
		return false, err
	}
	sc, err := storageclient.DialStorageFn(console)
	if err != nil {
		return false, err
	}
	defer sc.Close()
	ctx, cancel := core.ClientCtx()
	defer cancel()
	return sc.RemoveEnvironment(ctx, id, name)
}

// EnvRemoveCmd is `w17ctl infra env remove`.
type EnvRemoveCmd struct {
	Name       string `arg:"" name:"name" help:"The environment to remove."`
	OnServer   bool   `name:"on-server" help:"swarm, 0.3: first take its stack off its server (deploy/<name>/install/remove-stack.sh, run as root over SSH)."`
	Purge      bool   `name:"purge" help:"With --on-server: remove its data too — its volumes (the database among them) and its directory on the server. Not undone."`
	KeepTarget bool   `name:"keep-target" help:"Keep its target in w17/infra.yaml even when no other environment uses it."`
	// KeepConsole leaves the console's environment listed and fetchable.
	KeepConsole bool   `name:"keep-console" help:"Leave the console's environment as it is: listed, its values fetched by a deploy. Without it the console archives the environment (its values are kept; adding the environment again brings it back)."`
	Project     string `name:"project" placeholder:"ID" env:"W17_PROJECT_ID" help:"Project id for the console environment. Empty = the lock's."`
	Yes         bool   `name:"yes" help:"Skip the confirmation (scripts)."`
	fileFlags
}

// plan is the environment being removed, its stack name and the
// w17/infra.yaml paths that go: the environment, and its target when no other
// environment uses it (and --keep-target is not set).
func (c *EnvRemoveCmd) plan(view *codegenpb.LockView) (*codegenpb.LockInfraEnvironment, string, []string, error) {
	var env *codegenpb.LockInfraEnvironment
	for _, e := range view.GetInfra().GetEnvironments() {
		if e.GetName() == c.Name {
			env = e
		}
	}
	if env == nil {
		return nil, "", nil, fmt.Errorf("no environment %q (declared: %s)", c.Name, envNames(view.GetInfra()))
	}
	shared := false
	for _, e := range view.GetInfra().GetEnvironments() {
		if e.GetName() != c.Name && e.GetTarget() == env.GetTarget() {
			shared = true
		}
	}
	stack := env.GetStack()
	if stack == "" {
		stack = env.GetName()
	}
	unset := []string{"environments." + c.Name}
	if !shared && !c.KeepTarget && env.GetTarget() != "" {
		unset = append(unset, "targets."+env.GetTarget())
	}
	return env, stack, unset, nil
}

// runRemoveScript is the seam the tests replace: remove-stack.sh on the server.
var runRemoveScript = runInstallScript

func (c *EnvRemoveCmd) Run() error {
	const op = "infra env remove"
	if c.Purge && !c.OnServer {
		return fmt.Errorf("%s: --purge removes the data on the server — it needs --on-server", op)
	}
	view, err := core.DescribeInfraAt(op, c.Console, c.LockPath, false, "")
	if err != nil {
		return err
	}
	env, stack, unset, err := c.plan(view)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	if c.OnServer {
		if env.GetTargetKind() != "swarm" {
			return fmt.Errorf("%s: --on-server is swarm's; %s is a %s environment — its resources are Terraform's (deploy/%s/terraform)", op, c.Name, env.GetTargetKind(), c.Name)
		}
		ssh := env.GetHost().GetSsh()
		if ssh == "" {
			return fmt.Errorf("%s: environment %s names no server — nothing to take off one", op, c.Name)
		}
		lockAbs, err := filepath.Abs(c.LockPath)
		if err != nil {
			return err
		}
		envDir := filepath.Join(filepath.Dir(filepath.Dir(lockAbs)), "deploy", c.Name)
		if _, err := os.Stat(filepath.Join(envDir, "install", "remove-stack.sh")); err != nil {
			return fmt.Errorf("%s: deploy/%s/install/remove-stack.sh is not rendered — it comes with codegen 0.3; run `w17ctl codegen` (or remove the stack by hand)", op, c.Name)
		}
		what := "its services, its hosts on the server's edge, its networks and its firewall chain go; the data stays"
		if c.Purge {
			what = "its services, its hosts on the server's edge, its networks, its firewall chain AND ITS DATA (volumes, the database among them, and /opt/stack/" + stack + ") go — not undone"
		}
		if !c.Yes {
			if err := confirm(op, fmt.Sprintf("Stack %s comes off %s: %s.\n", stack, ssh, what), "nothing was removed",
				typed{"the environment's name", c.Name}); err != nil {
				return err
			}
		}
		var args []string
		if c.Purge {
			args = []string{"--purge"}
		}
		if err := runRemoveScript(os.Stdin, ssh, envDir, "deploy/"+c.Name, "remove-stack.sh", args); err != nil {
			return fmt.Errorf("%s: %w — w17/infra.yaml is unchanged", op, err)
		}
	}
	if err := editValues(op, c.fileFlags, nil, unset); err != nil {
		return err
	}
	fmt.Fprintf(core.Stdout, "%s: removed %s from w17/infra.yaml\n", op, strings.Join(unset, " and "))
	if !c.OnServer && env.GetTargetKind() == "swarm" && env.GetHost().GetSsh() != "" {
		fmt.Fprintf(core.Stdout, "%s: its stack %s still runs on %s — `w17ctl infra env remove %s --on-server` before this, next time; now: deploy/%s/install/remove-stack.sh on the server, as root\n", op, stack, env.GetHost().GetSsh(), c.Name, c.Name)
	}
	if c.KeepConsole {
		fmt.Fprintf(core.Stdout, "%s: the console's environment %s and its values stay (--keep-console)\n", op, c.Name)
	} else {
		switch removed, err := removeConsoleEnvFn(c.Console, c.Project, c.Name); {
		case status.Code(err) == codes.Unimplemented:
			fmt.Fprintf(core.Stdout, "%s: this console cannot remove an environment yet — its environment %s and its values stay (adding the environment again finds them)\n", op, c.Name)
		case err != nil:
			fmt.Fprintf(core.Stdout, "%s: the console's environment %s was not removed (%v) — `w17ctl env remove --name %s`, or remove it on the project's page\n", op, c.Name, err, c.Name)
		case removed:
			fmt.Fprintf(core.Stdout, "%s: the console's environment %s is removed: listed nowhere, its values kept and fetched by no deploy — `w17ctl infra env add %s …` brings it back with them\n", op, c.Name, c.Name)
		default:
			fmt.Fprintf(core.Stdout, "%s: the console lists no environment %s — nothing to remove there\n", op, c.Name)
		}
	}
	fmt.Fprintf(core.Stdout, "next:\n  w17ctl codegen    # drops deploy/%s and its workflow\n", c.Name)
	return nil
}
