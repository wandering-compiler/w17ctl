package infra

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/wandering-compiler/w17ctl/internal/core"
	"github.com/wandering-compiler/w17ctl/internal/remote"
	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
)

// SetupCmd is `w17ctl infra setup` — prepare one environment's server with
// the operator's own SSH key: copy deploy/<env>/install there and run its
// setup.sh as root. The server is its target's `ssh`; nothing about it is
// decided here, the script is the console's (rendered by codegen).
type SetupCmd struct {
	Env      string   `name:"env" required:"" help:"The environment whose server to prepare."`
	Args     []string `arg:"" optional:"" passthrough:"" help:"Passed to setup.sh after --, e.g. -- --backup-device /dev/disk/by-id/<id>."`
	LockPath string   `name:"lock" placeholder:"PATH" default:"w17/lock.yaml" help:"Path to the lock file."`
	Console  string   `name:"console" placeholder:"grpcs://HOST:PORT" env:"W17_CONSOLE_ADDR" help:"gRPC endpoint of the console (owns the lock). Optional — falls back to the console you are logged in to, then the binary's compile-time default."`
	// azure-containerapps: the whole environment from here (setup_azure.go).
	Repo            string `name:"repo" placeholder:"OWNER/NAME" help:"azure-containerapps: the GitHub repository whose w17-deploy-<env> workflow deploys (default: the origin remote)."`
	Deploy          bool   `name:"deploy" help:"azure-containerapps: start the first deploy when the setup is done (its infra job creates the infrastructure)."`
	FetchTokenStdin bool   `name:"fetch-token-stdin" help:"azure-containerapps: read the deploy bot's token (W17_FETCH_TOKEN) from stdin instead of asking on the terminal."`
}

func (c *SetupCmd) Run() error {
	view, err := core.DescribeInfraAt("infra setup", c.Console, c.LockPath, false, "")
	if err != nil {
		return err
	}
	env, err := FindEnv(view, c.Env)
	if err != nil {
		return fmt.Errorf("infra setup: %w", err)
	}
	if env.GetTargetKind() == "azure-containerapps" {
		lockAbs, err := filepath.Abs(c.LockPath)
		if err != nil {
			return err
		}
		if err := setupAzure(c, view, env, filepath.Dir(filepath.Dir(lockAbs))); err != nil {
			return fmt.Errorf("infra setup: %w", err)
		}
		return nil
	}
	if env.GetTargetKind() != "swarm" {
		return fmt.Errorf("infra setup: prepares a swarm server or a whole azure-containerapps environment; %s deploys onto %s (%s) — its README.md, First install", c.Env, env.GetTarget(), env.GetTargetKind())
	}
	target := env.GetHost().GetSsh()
	if target == "" {
		return fmt.Errorf("infra setup: environment %q names no server — `w17ctl infra set targets.%s.swarm.ssh=root@<server>`", c.Env, env.GetTarget())
	}
	lockAbs, err := filepath.Abs(c.LockPath)
	if err != nil {
		return err
	}
	envDir := filepath.Join(filepath.Dir(filepath.Dir(lockAbs)), "deploy", c.Env)
	if _, err := os.Stat(filepath.Join(envDir, "install", "setup.sh")); err != nil {
		return fmt.Errorf("infra setup: %s/install/setup.sh is missing — run `w17ctl codegen` first", envDir)
	}
	// The other machines plugin activations run on (deploy/<env>/machines/*,
	// decision a-plugins-services-run-on-another-machine), each set up after
	// this server, from its own install/ — read first, so a broken
	// machine.txt stops before anything ran.
	machines, err := remote.ReadMachines(envDir)
	if err != nil {
		return fmt.Errorf("infra setup: %w", err)
	}
	if err := setupServer(os.Stdin, target, envDir, "deploy/"+c.Env, c.Args); err != nil {
		return err
	}
	fmt.Fprintf(core.Stdout, "server %s is ready for environment %s\n", target, c.Env)
	for _, m := range machines {
		// setup.sh's arguments are this server's (a backup device): the
		// other machine backs nothing up.
		if err := setupServer(os.Stdin, m.SSH, m.Dir, "deploy/"+c.Env+"/machines/"+m.Name, nil); err != nil {
			return err
		}
		fmt.Fprintf(core.Stdout, "server %s (target %s) is ready for environment %s\n", m.SSH, m.Name, c.Env)
	}
	return nil
}

// setupServer copies dir's install/ (and hooks/) to target and runs its
// setup.sh there as root, with the operator's own SSH key; stdin is the
// terminal's ssh forwards (a sudo password).
func setupServer(stdin io.Reader, target, dir, label string, setupArgs []string) error {
	return runInstallScript(stdin, target, dir, label, "setup.sh", setupArgs)
}

// runInstallScript copies dir's install/ (and hooks/) to target and runs
// install/<script> there as root, as setupServer does setup.sh.
func runInstallScript(stdin io.Reader, target, dir, label, script string, setupArgs []string) error {
	tg, err := remote.Parse(target)
	if err != nil {
		return fmt.Errorf("infra setup: %w", err)
	}
	dest, port := tg.Dest(), tg.Port
	// install/ and, when the project has one, its own hooks/ (setup.sh runs
	// hooks/setup.sh) — laid out as on the server.
	archive, err := tarDirs(dir, "install", "hooks")
	if err != nil {
		return fmt.Errorf("infra setup: %w", err)
	}

	base := []string{"-p", port, "--", dest}
	// One connection uploads, a second one runs with a terminal: a non-root
	// user's sudo may ask for a password, which needs the tty the upload's
	// stdin (the archive) cannot be.
	var remoteDir bytes.Buffer
	fmt.Fprintf(core.Stdout, "copying %s/install to %s …\n", label, target)
	if err := remote.SSH(bytes.NewReader(archive), &remoteDir, append(base,
		`d=$(mktemp -d /tmp/w17-setup.XXXXXX) && tar -C "$d" -xf - && echo "$d"`)...); err != nil {
		return fmt.Errorf("infra setup: copying to %s: %w", target, err)
	}
	d := strings.TrimSpace(remoteDir.String())
	if !strings.HasPrefix(d, "/tmp/w17-setup.") || strings.ContainsAny(d, " '\"\n;$`\\") {
		return fmt.Errorf("infra setup: the server answered %q instead of the directory it unpacked into", d)
	}
	run := "bash " + d + "/install/" + script
	for _, a := range setupArgs {
		run += " " + remote.ShellQuote(a)
	}
	if user, _, _ := strings.Cut(dest, "@"); user != "root" {
		run = "sudo " + run
	}
	remoteCmd := run + `; rc=$?; rm -rf ` + d + `; exit $rc`
	if err := remote.SSH(stdin, core.Stdout, append([]string{"-t", "-p", port, "--", dest}, remoteCmd)...); err != nil {
		return fmt.Errorf("infra setup: %s on %s failed: %w", script, target, err)
	}
	return nil
}

// tarDirs archives the files under root/<sub> for each sub that exists, keeping
// each file's mode (the scripts are executable) and its root-relative path.
func tarDirs(root string, subs ...string) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, sub := range subs {
		dir := filepath.Join(root, sub)
		if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := tarInto(tw, root, dir); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func tarInto(tw *tar.Writer, root, dir string) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		body, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: filepath.ToSlash(rel), Mode: int64(info.Mode().Perm()), Size: int64(len(body))}); err != nil {
			return err
		}
		_, err = tw.Write(body)
		return err
	})
}

// FindEnv is one declared environment of the view, or a refusal naming the
// declared ones.
func FindEnv(view *codegenpb.LockView, name string) (*codegenpb.LockInfraEnvironment, error) {
	in := view.GetInfra()
	if in == nil {
		return nil, errors.New("no infrastructure declared — `w17ctl infra init`")
	}
	for _, e := range in.GetEnvironments() {
		if e.GetName() == name {
			return e, nil
		}
	}
	return nil, fmt.Errorf("no environment %q (declared: %s)", name, envNames(in))
}
