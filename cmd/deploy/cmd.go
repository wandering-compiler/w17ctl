// Package deploy implements `w17ctl deploy` — one person's way from the
// laptop to an environment, swarm or cloud. It
// runs what the deploy workflow runs, on the same generated scripts, with the
// operator's own credentials; what it skips is the review, the release branch
// and the record a CI run leaves — which is why it says so every time.
package deploy

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"golang.org/x/mod/semver"
	"golang.org/x/term"

	"github.com/wandering-compiler/w17ctl/internal/core"
	"github.com/wandering-compiler/w17ctl/internal/remote"
	"github.com/wandering-compiler/w17ctl/internal/stackship"
	"github.com/wandering-compiler/w17ctl/internal/storageclient"
	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
)

// Cmd is `w17ctl deploy`.
type Cmd struct {
	Env         string   `name:"env" required:"" help:"The environment to deploy (deploy/<env>/). Only from its deploy_branch (w17ctl infra show): another branch is refused."`
	From        string   `name:"from" placeholder:"ENV" help:"swarm, 0.3: promote — run the environment's deploy workflow on the images ENV runs (its last recorded release), nothing built. Needs the GitHub CLI (gh), signed in to the repository."`
	Expect      string   `name:"expect" placeholder:"FINGERPRINT" help:"swarm: deploy only if the server still holds the state w17ctl infra plan printed (its fingerprint) — refuses when someone deployed in between."`
	StateBucket string   `name:"state-bucket" env:"TF_STATE_BUCKET" help:"aws-ecs / gcp-cloudrun: the Terraform state bucket; azure-containerapps: <storage account>/<container> (deploy/<env>/terraform/bootstrap created it, its output state)."`
	WithTests   bool     `name:"with-tests" help:"Run the e2e suite (w17ctl test) first; a red suite stops the deploy."`
	AllowBreak  bool     `name:"allow-breaking" help:"The compat gate: deploy a change that breaks what a dev environment runs anyway (never into prod). Before the project's first prod release nothing is checked."`
	AllowDirty  bool     `name:"allow-dirty" help:"Deploy a tree with uncommitted changes (the images are then tagged as dirty)."`
	BuildFlags  []string `name:"build-flag" placeholder:"FLAG" help:"Passed to every docker build, e.g. --build-flag=--build-arg=X=1. Repeatable."`
	LockPath    string   `name:"lock" placeholder:"PATH" default:"w17/lock.yaml" help:"Path to the lock file."`
	Console     string   `name:"console" placeholder:"grpcs://HOST:PORT" env:"W17_CONSOLE_ADDR" help:"gRPC endpoint of the console. Optional — falls back to the console you are logged in to, then the binary's compile-time default."`

	// lockPinned: migrate generate changed the lock, which then wants a commit.
	lockPinned bool

	// stackDir is the environment's directory on its servers (stackship.StackDir).
	stackDir string
	// w17 runs another w17ctl command, as the deploy's steps do.
	w17 func(args ...string) error
}

const warning = `
⚠  w17ctl deploy is a SHORTCUT for one person's MVP or proof of concept, not the recommended
   way to deploy. The migrations it pins and the images it ships come from this laptop, not from
   a reviewed commit on a release branch, and no CI run records what went out. For anything
   other people rely on: ` + "`w17ctl target ci init`" + ` and the deploy workflow.
`

// run is the seam the tests replace: every local program (git, docker,
// rsync, this binary) goes through it, stdio attached.
var run = func(stdin io.Reader, stdout io.Writer, dir, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = dir, stdin, stdout, os.Stderr
	return cmd.Run()
}

// self is the path of this binary, for the steps that are other w17ctl commands.
var self = os.Executable

// fetchTokenVar names the token the values are fetched with (stackship).
const fetchTokenVar = stackship.FetchTokenVar

// fetchEnv is the seam the tests replace: the deploy bot's fetch
// (stackship.FetchEnv), one file per service into dir — or nothing.
var fetchEnv = stackship.FetchEnv

func (c *Cmd) Run() error {
	if c.From == "" {
		fmt.Fprint(core.Stdout, warning)
	}
	abs, err := filepath.Abs(c.LockPath)
	if err != nil {
		return err
	}
	root := filepath.Dir(filepath.Dir(abs))
	view, err := core.DescribeInfraAt("deploy", c.Console, c.LockPath, false, "")
	if err != nil {
		return err
	}
	var env *codegenpb.LockInfraEnvironment
	for _, e := range view.GetInfra().GetEnvironments() {
		if e.GetName() == c.Env {
			env = e
		}
	}
	if env == nil {
		return fmt.Errorf("deploy: no environment %q (`w17ctl infra show`)", c.Env)
	}
	c.stackDir = stackship.StackDir(env)
	kind := env.GetTargetKind()
	if c.From != "" {
		return c.promote(root, env, view.GetInfra().GetEnvironments())
	}
	var target remote.Target
	ssh := env.GetHost().GetSsh()
	switch kind {
	case "swarm":
		if ssh == "" {
			return fmt.Errorf("deploy: environment %q names no server — `w17ctl infra set targets.%s.swarm.ssh=root@<server>`, then `w17ctl infra setup --env %s`", c.Env, env.GetTarget(), c.Env)
		}
		if target, err = remote.Parse(ssh); err != nil {
			return fmt.Errorf("deploy: %w", err)
		}
	case "aws-ecs", "gcp-cloudrun", "azure-containerapps":
		if c.Expect != "" {
			return fmt.Errorf("deploy: --expect is a swarm fingerprint; on %s the Terraform state is the lock (`w17ctl infra plan` shows its plan)", kind)
		}
		if c.StateBucket == "" {
			return fmt.Errorf("deploy: the Terraform state bucket — --state-bucket or TF_STATE_BUCKET (deploy/%s/terraform/bootstrap created it)", c.Env)
		}
	default:
		return fmt.Errorf("deploy: environment %s has no known target kind (%q)", c.Env, kind)
	}
	if err := c.checkBranch(root, env); err != nil {
		return err
	}
	// The values come with the deploy bot's token, or — a person deploying
	// from their own machine — under a read code they type or pass in
	// $W17_SECRETS_CODE. Checked before anything runs: a run with neither
	// (CI without its secret) would mint migrations and then stop.
	if (kind != "swarm" || readsValues(filepath.Join(root, "deploy", c.Env))) &&
		os.Getenv(fetchTokenVar) == "" && os.Getenv("W17_SECRETS_CODE") == "" && !term.IsTerminal(int(os.Stdin.Fd())) {
		return fmt.Errorf("deploy: the values come from the console — set %s to the token of a machine account given Deploy access to %s on the project's page, "+
			"or deploy from a terminal (or with W17_SECRETS_CODE) to read them as yourself with a read code from that page", fetchTokenVar, c.Env)
	}

	dirty, sha, err := gitState(root)
	if err != nil {
		return err
	}
	if dirty && !c.AllowDirty {
		return errors.New("deploy: the tree has uncommitted changes — commit them (the images and the pinned migrations should match a commit), or pass --allow-dirty")
	}
	selfPath, err := self()
	if err != nil {
		return err
	}
	// The server's machine is asked before anything runs: one no image can be built
	// for is refused before the suite, the pinned migrations and the codegen, not
	// after them.
	var platform string
	if kind == "swarm" {
		if platform, err = serverPlatform(target); err != nil {
			return fmt.Errorf("deploy: %w", err)
		}
	}
	w17 := func(args ...string) error {
		if c.Console != "" {
			args = append(args, "--console", c.Console)
		}
		return run(os.Stdin, core.Stdout, root, selfPath, args...)
	}
	c.w17 = w17
	if c.WithTests {
		step("the e2e suite")
		if err := w17("test"); err != nil {
			return fmt.Errorf("deploy: the e2e suite failed — nothing was deployed: %w", err)
		}
	}
	// The compat gate, before anything is minted, built or shipped: once the
	// project is live, a schema that breaks what the environment runs stops
	// here (decision environments-as-tiers-on-shared-servers §4).
	step("the compat gate of " + c.Env)
	gate := []string{"env", "gate", "--env", c.Env, "--commit", sha}
	if c.AllowBreak {
		gate = append(gate, "--allow-breaking")
	}
	if err := w17(gate...); err != nil {
		return fmt.Errorf("deploy: the compat gate refused it — nothing was deployed: %w", err)
	}
	// A project with no proto tree deploys only its infrastructure (its
	// websites): it has no schema, so no migrations to mint.
	protoDir := strings.Trim(view.GetProtoDir(), "/")
	if protoDir == "" {
		protoDir = "proto"
	}
	mint, err := c.branchRule(view, env, root)
	if err != nil {
		return err
	}
	if dirExists(filepath.Join(root, protoDir)) && !mint {
		// An environment that takes any branch adds nothing to the chain
		// production walks: the migrations must be minted already.
		step("the migrations are minted and pinned (" + c.Env + " takes any branch, so it mints none)")
		if err := w17("migrate", "check", "--generated"); err != nil {
			return fmt.Errorf("deploy: %s takes any branch, so a deploy into it adds no migration to the project's chain, which production walks too — "+
				"mint them on the branch an environment deploys from (deploy_branch), or give %s a branch: `w17ctl infra set environments.%s.deploy_branch=<branch>`: %w", c.Env, c.Env, c.Env, err)
		}
	}
	if dirExists(filepath.Join(root, protoDir)) && mint {
		step("mint and pin the migrations")
		// migrate generate and codegen both run in root with their default lock,
		// w17/lock.yaml: that is the file generate pins and the images are built
		// for, so it is the one compared around the pin.
		pinned := filepath.Join(root, "w17", "lock.yaml")
		lockBefore, _ := os.ReadFile(pinned) // #nosec G304 -- the project's own lock
		if err := w17("migrate", "generate"); err != nil {
			return fmt.Errorf("deploy: migrate generate: %w", err)
		}
		lockAfter, _ := os.ReadFile(pinned) // #nosec G304 -- the project's own lock
		c.lockPinned = !bytes.Equal(lockBefore, lockAfter)
	}
	step("render the code and deploy/" + c.Env + " for the pinned lock")
	// --force as the workflows run it: the images are built from what the console
	// generates for this lock, whatever an older run left on disk.
	if err := w17("codegen", "--force"); err != nil {
		return fmt.Errorf("deploy: codegen: %w", err)
	}
	envDir := filepath.Join(root, "deploy", c.Env)
	// The other machines plugin activations run on: asked for their machine
	// type before the values are fetched, because the images are built once,
	// for this environment's server.
	var machines []remote.Machine
	if kind == "swarm" {
		if machines, err = remote.ReadMachines(envDir); err != nil {
			return fmt.Errorf("deploy: %w", err)
		}
		for _, m := range machines {
			for _, name := range m.Images {
				if !imageRef.MatchString(name) {
					return fmt.Errorf("deploy: %s/machine.txt: %q is not an image name", m.Dir, name)
				}
			}
			p, err := serverPlatform(m.Target)
			if err != nil {
				return fmt.Errorf("deploy: %w", err)
			}
			if p != platform {
				return fmt.Errorf("deploy: target %s (%s) is %s and %s is %s — the images are built once, so every machine of an environment must be the same kind", m.Name, m.SSH, p, ssh, platform)
			}
		}
	}

	// The values are fetched once the tree is known to be deployable and is
	// rendered for this lock: the check against each service's .env.example
	// must see the services and keys this deploy runs, not the ones an older
	// render left on disk; and a fetch is a hand-out the console records, so a
	// deploy that was never going to run should not make one.
	ref := sha
	if dirty {
		ref += "-dirty"
	}
	valuesDir, err := os.MkdirTemp("", "w17-values-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(valuesDir) }()
	if kind == "swarm" && !readsValues(envDir) {
		// A stack of websites: no service reads a value the console holds.
		fmt.Fprintf(core.Stdout, "env values: none — no service of the stack reads one\n")
	} else {
		fmt.Fprintf(core.Stdout, "env values: from the console\n")
		if err := fetchEnv(root, selfPath, abs, c.Console, c.Env, ref, valuesDir, kind != "swarm"); err != nil {
			return fmt.Errorf("deploy: fetching %s's values: %w", c.Env, err)
		}
	}

	if kind != "swarm" {
		return c.deployCloud(root, envDir, kind, env, view, valuesDir, sha, dirty)
	}
	if c.Expect != "" {
		fp, err := target.Fingerprint(c.stackDir)
		if err != nil {
			return fmt.Errorf("deploy: %w", err)
		}
		if fp != c.Expect {
			return fmt.Errorf("deploy: the server holds %s, not the %s the plan was made against — someone deployed in between; run `w17ctl infra plan --env %s` again", fp, c.Expect, c.Env)
		}
	}
	if c.Expect != "" && len(machines) > 0 {
		// infra plan fingerprints the environment's server only.
		fmt.Fprintf(core.Stdout, "--expect checked %s only, not the plugin target(s) it deploys to as well\n", ssh)
	}
	images, err := readImages(filepath.Join(envDir, "install", "images.txt"))
	if err != nil {
		return fmt.Errorf("deploy: %w", err)
	}
	images, custom, err := withCustomImages(images, filepath.Join(root, "deploy", "images.custom.txt"))
	if err != nil {
		return fmt.Errorf("deploy: %w", err)
	}
	tag := "sha-" + sha
	if dirty {
		tag += "-dirty"
	}
	// A stack that runs no database (a project of websites only) has no
	// services/postgres and no stack-postgres image: PG_TAG goes out empty.
	pgTag := ""
	if pgDir := filepath.Join(envDir, "services", "postgres"); dirExists(pgDir) {
		h, err := dirHash(pgDir)
		if err != nil {
			return fmt.Errorf("deploy: %w", err)
		}
		pgTag = "pg-" + h
	}
	prefix := "w17local/" + imageName(view.GetProject())

	step("build the images for " + platform + ", the server's platform")
	var refs []string
	for _, im := range images {
		ref := prefix + "/" + im.name + ":" + tag
		if im.name == stackPostgres {
			ref = prefix + "/stack-postgres:" + pgTag
		}
		args := []string{"build", "-q"}
		if !ownPlatform(c.BuildFlags) {
			args = append(args, "--platform", platform)
		}
		args = append(args, c.BuildFlags...)
		for _, a := range im.buildArgs {
			args = append(args, "--build-arg", a)
		}
		if im.target != "" {
			args = append(args, "--target", im.target)
		}
		args = append(args, "-t", ref, "-f", im.dockerfile, im.context)
		if err := run(nil, core.Stdout, root, "docker", args...); err != nil {
			return fmt.Errorf("deploy: build %s: %w", im.name, err)
		}
		refs = append(refs, ref)
	}

	step("ship the images to " + ssh + " (no registry: docker save | docker load)")
	if err := shipImages(target, root, refs); err != nil {
		return fmt.Errorf("deploy: loading the images on %s: %w", ssh, err)
	}

	stack := c.stackDir
	step("the stack's files")
	if err := stackship.SendFiles(run, target, root, envDir, stack); err != nil {
		return fmt.Errorf("deploy: %w", err)
	}

	step("the env files, from the console into ssh")
	if err := stackship.SendEnv(target, valuesDir, stack); err != nil {
		return fmt.Errorf("deploy: %w", err)
	}

	exports := fmt.Sprintf("export DEPLOY_TAG=%s PG_TAG=%s IMAGE_PREFIX=%s CUSTOM_IMAGES=%s REGISTRY=\n",
		remote.ShellQuote(tag), remote.ShellQuote(pgTag), remote.ShellQuote(prefix), remote.ShellQuote(strings.Join(custom, " ")))
	where := ssh
	if len(machines) > 0 {
		// Fingerprints cross the machines both ways (decision
		// a-plugins-services-run-on-another-machine): this server's
		// identities first, then each machine, then this server in full.
		step("deploy-server.sh --mint-only — this server's identities, on " + ssh)
		var minted bytes.Buffer
		if err := deployServer(target, stack, exports, "--mint-only", io.MultiWriter(core.Stdout, &minted)); err != nil {
			return fmt.Errorf("deploy: deploy-server.sh --mint-only: %w", err)
		}
		mainFP := fingerprints(minted.String())
		var machineFP []string
		for _, m := range machines {
			fp, err := c.deployMachine(m, prefix, tag, pgTag, refs, mainFP, valuesDir)
			if err != nil {
				return err
			}
			machineFP = append(machineFP, fp...)
			where += ", " + m.SSH
		}
		if len(machineFP) > 0 {
			exports += "export " + strings.Join(machineFP, " ") + "\n"
		}
	}
	step("deploy-server.sh — blue/green on " + ssh)
	if err := deployServer(target, stack, exports, "", core.Stdout); err != nil {
		return fmt.Errorf("deploy: deploy-server.sh: %w", err)
	}
	c.record(sha)
	fmt.Fprint(core.Stdout, c.deployed(tag, where))
	fmt.Fprint(core.Stdout, warning)
	return nil
}

// stackPostgres is the image every Postgres server runs, tagged by its
// content (PG_TAG) rather than the deploy's tag.
const stackPostgres = "stack-postgres"

// rsyncFlags copy a stack's files to a server as root's, read-only to others.
var rsyncFlags = stackship.RsyncFlags

// fingerprintLine is how a deploy-server.sh hands a fingerprint to the
// deploy, for the other machine.
var fingerprintLine = regexp.MustCompile(`(?m)^fingerprint (W17_FP_[A-Z0-9_]+)=([A-Za-z0-9:+/=_.-]+)\r?$`)

// fingerprints are the `fingerprint VAR=value` lines of a deploy-server.sh's
// output, as shell assignments.
func fingerprints(out string) []string {
	var fps []string
	for _, m := range fingerprintLine.FindAllStringSubmatch(out, -1) {
		fps = append(fps, m[1]+"="+remote.ShellQuote(m[2]))
	}
	return fps
}

// deployMachine deploys one other machine — a plugin target, or a database
// server's machine: its images, its files (and the values of the services it
// runs, for a database machine), and its deploy-server.sh with this server's
// fingerprints. It returns the fingerprints minted there that this server
// reads.
func (c *Cmd) deployMachine(m remote.Machine, prefix, tag, pgTag string, refs, mainFP []string, valuesDir string) ([]string, error) {
	stack := c.stackDir
	var ship []string
	for _, name := range m.Images {
		ref := prefix + "/" + name + ":" + tag
		if name == stackPostgres {
			// Tagged by its content, like on this server.
			ref = prefix + "/" + name + ":" + pgTag
		}
		if !slices.Contains(refs, ref) {
			return nil, fmt.Errorf("deploy: target %s runs image %s, which this deploy did not build (install/images.txt, deploy/images.custom.txt) — run `w17ctl codegen`", m.Name, name)
		}
		ship = append(ship, ref)
	}
	step(fmt.Sprintf("ship %d images to %s (target %s)", len(ship), m.SSH, m.Name))
	if err := shipImages(m.Target, m.Dir, ship); err != nil {
		return nil, fmt.Errorf("deploy: loading the images on %s: %w", m.SSH, err)
	}
	step("target " + m.Name + "'s files")
	args := append(append([]string(nil), rsyncFlags...), m.Target.RsyncArgs()...)
	srcs := []string{"services", "install"}
	if _, err := os.Stat(filepath.Join(m.Dir, "stack-limits.sh")); err == nil {
		// A database machine's: its scripts and compose files read the environment's limits.
		srcs = append(srcs, "stack-limits.sh")
	}
	if st, err := os.Stat(filepath.Join(m.Dir, "hooks")); err == nil && st.IsDir() {
		srcs = append(srcs, "hooks")
	} else if err := m.Target.Run(nil, io.Discard, m.Target.Sudo("rm -rf "+stack+"/hooks")); err != nil {
		return nil, fmt.Errorf("deploy: removing %s/hooks on %s: %w", stack, m.SSH, err)
	}
	if err := run(nil, core.Stdout, m.Dir, "rsync", append(append(args, "--exclude", ".env*"), append(srcs, m.Target.Dest()+":"+stack+"/")...)...); err != nil {
		return nil, fmt.Errorf("deploy: rsync to %s: %w", m.SSH, err)
	}
	if len(m.Envs) > 0 {
		step("the env files of " + strings.Join(m.Envs, ", ") + ", into ssh on " + m.SSH)
		if err := stackship.SendEnvOf(m.Target, valuesDir, stack, m.Envs); err != nil {
			return nil, fmt.Errorf("deploy: target %s: %w", m.Name, err)
		}
	}
	step("deploy-server.sh — target " + m.Name + " on " + m.SSH)
	exports := fmt.Sprintf("export DEPLOY_TAG=%s IMAGE_PREFIX=%s\n", remote.ShellQuote(tag), remote.ShellQuote(prefix))
	if slices.Contains(m.Images, stackPostgres) {
		exports += "export PG_TAG=" + remote.ShellQuote(pgTag) + "\n"
	}
	if len(mainFP) > 0 {
		exports += "export " + strings.Join(mainFP, " ") + "\n"
	}
	var out bytes.Buffer
	if err := deployServer(m.Target, stack, exports, "", io.MultiWriter(core.Stdout, &out)); err != nil {
		return nil, fmt.Errorf("deploy: deploy-server.sh on target %s: %w — the environment's own server got its files and minted its identities, and runs as before", m.Name, err)
	}
	return fingerprints(out.String()), nil
}

// deployServer runs stack's install/deploy-server.sh (with arg, when one is
// given) on t as root, the exports read from stdin, never on a command line.
func deployServer(t remote.Target, stack, exports, arg string, out io.Writer) error {
	script := "set -a; . /dev/stdin; set +a; exec " + stack + "/install/deploy-server.sh"
	if arg != "" {
		script += " " + arg
	}
	return t.Run(strings.NewReader(exports), out, t.Sudo("bash -c "+remote.ShellQuote(script)))
}

// shipImages streams `docker save` of refs (run in dir) into the server's
// `docker load`: no registry.
func shipImages(t remote.Target, dir string, refs []string) error {
	pr, pw := io.Pipe()
	go func() {
		pw.CloseWithError(run(nil, pw, dir, "docker", append([]string{"save"}, refs...)...))
	}()
	err := t.Run(pr, io.Discard, t.Sudo("docker load -q"))
	// A load that stopped reading must not leave the save blocked on the pipe.
	_ = pr.CloseWithError(io.ErrClosedPipe)
	return err
}

// serverPlatform is the docker platform of the server's machine: the images
// are built for it, whatever this one is. Without `--platform` docker builds
// for the laptop, and an amd64 image on an arm64 server starts and dies with
// "exec format error" on every task — a restart loop that names no cause.
func serverPlatform(target remote.Target) (string, error) {
	var out strings.Builder
	if err := target.Run(nil, &out, "uname -m"); err != nil {
		return "", fmt.Errorf("asking %s for its machine type: %w", target.Dest(), err)
	}
	// The last line: a shell profile that prints on a non-interactive login
	// comes before the answer, never after it.
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	switch m := strings.TrimSpace(lines[len(lines)-1]); m {
	case "x86_64", "amd64":
		return "linux/amd64", nil
	case "aarch64", "arm64":
		return "linux/arm64", nil
	default:
		return "", fmt.Errorf("%s is a %q machine; the images build for linux/amd64 and linux/arm64 only", target.Dest(), m)
	}
}

// ownPlatform reports whether the build flags already choose the platform
// (`--build-flag=--platform=…`, the way to reach another machine before the
// server was asked): docker's --platform is a list, and a second one would
// turn every build into a multi-platform build the default driver refuses.
func ownPlatform(flags []string) bool {
	for _, f := range flags {
		if f == "--platform" || strings.HasPrefix(f, "--platform=") {
			return true
		}
	}
	return false
}

// imageName turns the lock's project name into a docker repository component
// (lower-case alphanumerics separated by single . _ or -).
func imageName(project string) string {
	n := strings.Trim(regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(strings.ToLower(project), "-"), "-")
	if n == "" {
		return "project"
	}
	return n
}

func step(s string) { fmt.Fprintf(core.Stdout, "\n── %s\n", s) }

// checkBranch is the environments' branch rule: a deploy from a working copy
// runs `migrate generate`, so a deploy into
// an environment from a branch other than its deploy_branch would add that
// branch's migrations to the one chain every environment walks. The lock's
// deploy_branch is resolved: "" is any branch (`"*"`, or no default), a prod
// environment without one is `production`. The checkout's branch is git's;
// on a detached checkout, W17_INITIATIVE's, as every branch-reading command
// reads it. There is no override: an environment that should take any branch
// says so in w17/infra.yaml, where it is reviewed. A promotion (--from) never
// gets here — it builds nothing and its workflow keeps the rule itself.
func (c *Cmd) checkBranch(root string, env *codegenpb.LockInfraEnvironment) error {
	want := env.GetDeployBranch()
	if want == "" {
		return nil
	}
	var out bytes.Buffer
	if err := run(nil, &out, root, "git", "branch", "--show-current"); err != nil {
		return fmt.Errorf("deploy: environment %s deploys only from branch %q, and git cannot say which branch this checkout is on: %w", c.Env, want, err)
	}
	branch := strings.TrimSpace(out.String())
	if branch == "" {
		b, err := storageclient.BranchFromEnv()
		if err != nil {
			return fmt.Errorf("deploy: %w", err)
		}
		branch = b
	}
	switch branch {
	case want:
		return nil
	case "":
		return fmt.Errorf("deploy: environment %s deploys only from branch %q, and this checkout is on no branch (a detached HEAD) — check out %s, or set %s to the branch being built",
			c.Env, want, want, storageclient.InitiativeEnv)
	}
	return fmt.Errorf("deploy: environment %s deploys only from branch %q (its deploy_branch), and this checkout is on %q — "+
		"a deploy from another branch would add that branch's migrations to the chain every environment walks. "+
		"Merge into %s and deploy from there, or promote what another environment runs (--from). "+
		"An environment of your own that should take any branch: `w17ctl infra set environments.%s.deploy_branch=*`",
		c.Env, want, branch, want, c.Env)
}

// gitState: whether the tree has uncommitted changes, and HEAD's short sha.
func gitState(root string) (dirty bool, sha string, err error) {
	var out bytes.Buffer
	if err := run(nil, &out, root, "git", "rev-parse", "--short=7", "HEAD"); err != nil {
		return false, "", errors.New("deploy: not a git repository with a commit — the images are tagged by the commit they are built from")
	}
	sha = strings.TrimSpace(out.String())
	out.Reset()
	if err := run(nil, &out, root, "git", "status", "--porcelain"); err != nil {
		return false, "", fmt.Errorf("deploy: git status: %w", err)
	}
	return strings.TrimSpace(out.String()) != "", sha, nil
}

// image is one line of images.txt / images.custom.txt: <image> <context>
// <Dockerfile> [+target=<stage>] [+lock] [KEY=VALUE …] — the trailing pairs
// are build arguments (a value of exactly ${VAR} is that variable); +lock (a cloud bundle) layers the lock and the
// fixtures on top.
type image struct {
	name, context, dockerfile string
	target                    string
	lock                      bool
	buildArgs                 []string
}

var buildArg = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=\S*$`)

// envRefArg is a build argument's value naming a variable: exactly `${VAR}`.
var envRefArg = regexp.MustCompile(`^\$\{([A-Za-z_][A-Za-z0-9_]*)\}$`)

func readImages(path string) ([]image, error) {
	f, err := os.Open(path) // #nosec G304 -- the project's own generated file
	if err != nil {
		return nil, fmt.Errorf("%s: %w — run `w17ctl codegen`", path, err)
	}
	defer func() { _ = f.Close() }()
	var out []image
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) < 3 {
			return nil, fmt.Errorf("%s: %q is not <image> <context> <Dockerfile> [KEY=VALUE …]", path, line)
		}
		im := image{name: parts[0], context: parts[1], dockerfile: parts[2]}
		for _, a := range parts[3:] {
			switch {
			case strings.HasPrefix(a, "+target="):
				im.target = strings.TrimPrefix(a, "+target=")
			case a == "+lock":
				im.lock = true
			case buildArg.MatchString(a):
				k, v, _ := strings.Cut(a, "=")
				if m := envRefArg.FindStringSubmatch(v); m != nil {
					// ${VAR}: this shell's variable, as the build workflow takes
					// the job's — never an empty one baked in.
					val := os.Getenv(m[1])
					if val == "" {
						return nil, fmt.Errorf("%s: %q — $%s is not set (the build workflow takes it from w17/infra.yaml ci.setup; set it here to deploy by hand)", path, line, m[1])
					}
					a = k + "=" + val
				}
				im.buildArgs = append(im.buildArgs, a)
			default:
				return nil, fmt.Errorf("%s: %q — %q is not a KEY=VALUE build argument", path, line, a)
			}
		}
		out = append(out, im)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s lists no image", path)
	}
	return out, sc.Err()
}

// withCustomImages applies deploy/images.custom.txt (yours, optional; same
// format as images.txt): a name images.txt has is built your way instead, a new
// name is an extra image, built and shipped like the bundles — for your extra
// services. Returns the merged list and the new names.
func withCustomImages(images []image, path string) ([]image, []string, error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return images, nil, nil
	}
	custom, err := readImages(path)
	if err != nil {
		return nil, nil, err
	}
	var added []string
	for _, c := range custom {
		if c.name == stackPostgres {
			return nil, nil, fmt.Errorf("%s: stack-postgres is the stack's own (content-hashed from deploy/<env>/services/postgres) and cannot be replaced", path)
		}
		if !imageRef.MatchString(c.name) {
			return nil, nil, fmt.Errorf("%s: %q is not an image name", path, c.name)
		}
		if i := slices.IndexFunc(images, func(im image) bool { return im.name == c.name }); i >= 0 {
			images[i] = c
			continue
		}
		images = append(images, c)
		added = append(added, c.name)
	}
	return images, added, nil
}

var imageRef = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// withNamedCustomImages adds the images of deploy/images.custom.txt that a
// cloud environment's images.txt names on a `# +custom <image>` line — only
// those, and never in place of one images.txt builds.
func withNamedCustomImages(images []image, listPath, customPath string) ([]image, error) {
	raw, err := os.ReadFile(listPath) // #nosec G304 -- the project's own generated file
	if err != nil {
		return nil, err
	}
	var names []string
	for _, line := range strings.Split(string(raw), "\n") {
		if f := strings.Fields(line); len(f) >= 3 && f[0] == "#" && f[1] == "+custom" {
			names = append(names, f[2])
		}
	}
	if len(names) == 0 {
		return images, nil
	}
	if _, err := os.Stat(customPath); err != nil {
		return nil, fmt.Errorf("%s names images of %s (%s), and there is none: %w", listPath, customPath, strings.Join(names, ", "), err)
	}
	custom, err := readImages(customPath)
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		i := slices.IndexFunc(custom, func(im image) bool { return im.name == n })
		if i < 0 {
			return nil, fmt.Errorf("%s names image %s, which %s does not list (<image> <context> <Dockerfile> [KEY=VALUE …])", listPath, n, customPath)
		}
		if slices.ContainsFunc(images, func(im image) bool { return im.name == n }) {
			return nil, fmt.Errorf("%s: image %s is built by the environment already — rename it in %s", customPath, n, customPath)
		}
		images = append(images, custom[i])
	}
	return images, nil
}

// readsValues reports whether a service of the stack rendered in envDir reads
// values the console holds — has a services/<name>/.env.example — or the stack
// is not rendered yet (and so may). A stack of websites has none.
func readsValues(envDir string) bool {
	if !dirExists(filepath.Join(envDir, "services")) {
		return true
	}
	examples, _ := filepath.Glob(filepath.Join(envDir, "services", "*", ".env.example"))
	return len(examples) > 0
}

// dirExists reports whether dir is a directory.
func dirExists(dir string) bool {
	fi, err := os.Stat(dir)
	return err == nil && fi.IsDir()
}

// dirHash is the content hash of a directory's files (names and bytes, .env*
// excluded): the stack-postgres tag changes exactly when its files do.
func dirHash(dir string) (string, error) {
	var paths []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), ".env") {
			return err
		}
		paths = append(paths, p)
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, p := range paths {
		b, err := os.ReadFile(p) // #nosec G304 -- files of the project's own deploy tree
		if err != nil {
			return "", err
		}
		rel, _ := filepath.Rel(dir, p)
		fmt.Fprintf(h, "%x  ./%s\n", sha256.Sum256(b), filepath.ToSlash(rel))
	}
	return fmt.Sprintf("%x", h.Sum(nil))[:12], nil
}

// deployed is the closing line: where the tag went, and — only when this
// run's migrate generate changed the lock — that the lock wants a commit.
func (c *Cmd) deployed(tag, where string) string {
	if c.lockPinned {
		return fmt.Sprintf("\ndeployed %s (%s) to %s — commit the lock: migrate generate pinned new migrations in it.\n", tag, c.Env, where)
	}
	return fmt.Sprintf("\ndeployed %s (%s) to %s.\n", tag, c.Env, where)
}

// promote runs the environment's deploy workflow with its `from` input: the
// images another environment runs, by the release its own deploy recorded —
// nothing is built here or there (decision
// environments-as-tiers-on-shared-servers §3). It goes through the workflow,
// not this laptop: the release record and the registry token are GitHub's.
func (c *Cmd) promote(root string, env *codegenpb.LockInfraEnvironment, all []*codegenpb.LockInfraEnvironment) error {
	if env.GetTargetKind() != "swarm" {
		return fmt.Errorf("deploy --from: %s is a %s environment — promotion is swarm's", c.Env, env.GetTargetKind())
	}
	if c.From == c.Env {
		return fmt.Errorf("deploy --from: %s is the environment being deployed — name the one it promotes from", c.From)
	}
	if c.Expect != "" || c.WithTests || c.AllowDirty || len(c.BuildFlags) > 0 {
		return errors.New("deploy --from: --expect, --with-tests, --allow-dirty and --build-flag are a laptop deploy's; a promotion builds and tests nothing (the source environment's deploy did)")
	}
	var from *codegenpb.LockInfraEnvironment
	var names []string
	for _, e := range all {
		if e.GetName() != c.Env && e.GetTargetKind() == "swarm" {
			names = append(names, e.GetName())
		}
		if e.GetName() == c.From {
			from = e
		}
	}
	if from == nil || from.GetTargetKind() != "swarm" {
		return fmt.Errorf("deploy --from: %q is not a swarm environment of this project (%s)", c.From, strings.Join(names, ", "))
	}
	// promotes_from states the order of tiers: set, it is the one source. The
	// generated workflow refuses another one too; this says so before gh runs.
	only, err := promotesFrom(c.LockPath, c.Env)
	if err != nil {
		return fmt.Errorf("deploy --from: %w", err)
	}
	if only != "" && only != c.From {
		return fmt.Errorf("deploy --from: %s is promoted from %s only (environments.%s.promotes_from in w17/infra.yaml) — `w17ctl deploy --env %s --from %s`, or change promotes_from in a reviewed commit", c.Env, only, c.Env, c.Env, only)
	}
	workflow := "w17-deploy-" + c.Env + ".yaml"
	fmt.Fprintf(core.Stdout, "Promoting to %s the release %s runs: the %s workflow, input from=%s.\n", c.Env, c.From, workflow, c.From)
	args := []string{"workflow", "run", workflow, "-f", "from=" + c.From}
	if c.AllowBreak {
		args = append(args, "-f", "allow_breaking=true")
	}
	if err := run(nil, core.Stdout, root, "gh", args...); err != nil {
		return fmt.Errorf("deploy --from: gh workflow run %s: %w — or run it from Actions → Deploy %s → Run workflow, with from: %s (the workflow is 0.3's: `w17ctl target ci init` writes it)", workflow, err, c.Env, c.From)
	}
	fmt.Fprintf(core.Stdout, "Started — `gh run watch` follows it.\n")
	return nil
}

// record reports the deployed schema live in the environment — the baseline
// its next deploy is gated against. The deploy already succeeded: a failed
// record is said, not raised.
func (c *Cmd) record(sha string) {
	if c.w17 == nil {
		return
	}
	if err := c.w17("env", "record", "--env", c.Env, "--commit", sha); err != nil {
		fmt.Fprintf(core.Stdout, "\nWARNING: deployed, but the release was not recorded (%v) — the next deploy of %s is gated against the release before it; run `w17ctl env record --env %s --commit %s`\n", err, c.Env, c.Env, sha)
	}
}

// branchRule is the deploy's branch binding on the 0.3 line (decision
// environments-as-tiers-on-shared-servers §4): an environment with a
// deploy_branch takes a deploy from that branch alone, and only such a deploy
// mints migrations — one chain per connection, which every environment and
// production walk, extended only by a branch some environment deploys from. An
// environment that takes any branch mints none. Before 0.3 (or with a console
// that does not say the line) it is not applied: mint is true, as it was.
func (c *Cmd) branchRule(view *codegenpb.LockView, env *codegenpb.LockInfraEnvironment, root string) (mint bool, err error) {
	if !line03(view) {
		return true, nil
	}
	want := env.GetDeployBranch()
	if want == "" || want == "*" {
		return false, nil
	}
	var out bytes.Buffer
	if err := run(nil, &out, root, "git", "rev-parse", "--abbrev-ref", "HEAD"); err != nil {
		return false, fmt.Errorf("deploy: git rev-parse: %w", err)
	}
	if got := strings.TrimSpace(out.String()); got != want {
		return false, fmt.Errorf("deploy: %s deploys from branch %s (its deploy_branch), and this checkout is on %s — switch to %s, "+
			"or deploy a tier that takes this branch; the branch is what decides which migrations join the chain production walks", c.Env, want, got, want)
	}
	return true, nil
}

// line03 reports whether the project generates on the 0.3 line or newer,
// as the console says it (the lock view's sdk floor).
func line03(view *codegenpb.LockView) bool {
	f := view.GetSdkFloor()
	return semver.IsValid(f) && semver.Compare(semver.MajorMinor(f), "v0.3") >= 0
}
