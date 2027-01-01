package infra

import (
	"bytes"
	"crypto/sha1" // #nosec G505 -- a name suffix, not a security boundary (cloud.AzureSuffix)
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/term"

	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
)

// An azure-containerapps environment comes up from w17 with one command and
// the operator's own sign-ins (az login, gh auth login): `w17ctl infra setup
// --env <env>` runs the environment's bootstrap (resource group, state
// storage, deploy identity), keeps the bootstrap's state in the storage it
// creates, writes the GitHub environment and its variables, and stores the
// deploy bot's token as its secret. The infrastructure itself is created by
// the deploy workflow's first run (its infra job), and the custom domains are
// bound by the first deploy that finds their DNS records. Every step is
// idempotent: run it again to repair or to move machines.

// azureGitHubVars are the bootstrap's outputs the deploy workflow reads, as
// GitHub environment variables.
var azureGitHubVars = []struct{ variable, output string }{
	{"AZURE_CLIENT_ID", "client_id"},
	{"AZURE_TENANT_ID", "tenant_id"},
	{"AZURE_SUBSCRIPTION_ID", "subscription_id"},
	{"TF_STATE_BUCKET", "state"},
}

// fetchTokenSecret is the GitHub environment secret the workflow fetches the
// environment's values with.
const fetchTokenSecret = "W17_FETCH_TOKEN" // #nosec G101 -- the secret's name, not its value

// cmdRunner runs a command in dir; stdin and stdout may be nil. Stderr goes to
// the operator.
type cmdRunner func(dir string, stdin io.Reader, stdout io.Writer, name string, args ...string) error

func execRunner(dir string, stdin io.Reader, stdout io.Writer, name string, args ...string) error {
	c := exec.Command(name, args...) // #nosec G204 -- fixed tools, arguments from the lock and the bootstrap
	c.Dir, c.Stdin, c.Stderr = dir, stdin, os.Stderr
	c.Stdout = stdout
	if stdout == nil {
		c.Stdout = os.Stderr
	}
	return c.Run()
}

// azureSetup is one run of the Azure setup.
type azureSetup struct {
	run       cmdRunner
	lookPath  func(string) (string, error)
	out       io.Writer
	sleep     func(time.Duration)
	readToken func() (string, error) // nil: no terminal and no --fetch-token-stdin

	root, env, project, subscription, repo string
	deploy                                 bool
}

// output runs a command and returns its trimmed stdout.
func (s *azureSetup) output(dir, name string, args ...string) (string, error) {
	var b bytes.Buffer
	err := s.run(dir, nil, &b, name, args...)
	return strings.TrimSpace(b.String()), err
}

func (s *azureSetup) say(format string, a ...any) { fmt.Fprintf(s.out, format+"\n", a...) }

// azureStateStorage mirrors cloud.AzureStateStorage: the bootstrap's state is
// found under it before anything is applied (TestAzureStateStorageVector).
func azureStateStorage(subscription, project, env string) string {
	h := sha1.Sum([]byte(subscription + "/" + project + "/" + env)) // #nosec G401 -- a name suffix
	var b strings.Builder
	for _, r := range strings.ToLower(env) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	name := "tfw17" + hex.EncodeToString(h[:])[:6] + b.String()
	if len(name) > 24 {
		name = name[:24]
	}
	return name
}

var githubRemote = regexp.MustCompile(`github\.com[:/]([^/\s]+/[^/\s]+?)(?:\.git)?/?$`)

// repoFromRemote is owner/name of a GitHub remote URL, "" when it is not one.
func repoFromRemote(url string) string {
	if m := githubRemote.FindStringSubmatch(strings.TrimSpace(url)); m != nil {
		return m[1]
	}
	return ""
}

func (s *azureSetup) Run() error {
	for _, tool := range []string{"az", "terraform", "gh", "git"} {
		if _, err := s.lookPath(tool); err != nil {
			return fmt.Errorf("%s is not installed — the setup runs the bootstrap with az and terraform, and writes the GitHub environment with gh", tool)
		}
	}
	sub, err := s.output(s.root, "az", "account", "show", "--query", "id", "--output", "tsv")
	if err != nil || sub == "" {
		return fmt.Errorf("az is not signed in — `az login` (with Owner on subscription %s) first", s.subscription)
	}
	if !strings.EqualFold(sub, s.subscription) {
		return fmt.Errorf("az is signed in to subscription %s, and %s lives in %s — `az account set --subscription %s`", sub, s.env, s.subscription, s.subscription)
	}
	if err := s.run(s.root, nil, io.Discard, "gh", "auth", "status"); err != nil {
		return fmt.Errorf("gh is not signed in — `gh auth login` (with admin on the repository) first")
	}
	if s.repo == "" {
		url, _ := s.output(s.root, "git", "remote", "get-url", "origin")
		if s.repo = repoFromRemote(url); s.repo == "" {
			return fmt.Errorf("the repository's origin (%q) is not on GitHub — name it with --repo owner/name", url)
		}
	}
	dir := filepath.Join(s.root, "deploy", s.env, "terraform", "bootstrap")
	if _, err := os.Stat(filepath.Join(dir, "main.tf")); err != nil {
		return fmt.Errorf("%s/main.tf is missing — run `w17ctl codegen` first", dir)
	}

	// 1. The bootstrap, its state kept in the storage account it creates.
	account := azureStateStorage(s.subscription, s.project, s.env)
	key := "w17/" + s.env + "-bootstrap.tfstate"
	state := filepath.Join(dir, "terraform.tfstate")
	s.say("1/4  the bootstrap of %s (resource group, state storage %s, deploy identity)", s.env, account)
	if err := s.restoreState(dir, account, key, state); err != nil {
		return err
	}
	if err := s.run(dir, nil, nil, "terraform", "init", "-input=false"); err != nil {
		return fmt.Errorf("bootstrap: terraform init: %w", err)
	}
	if err := s.run(dir, nil, nil, "terraform", "apply", "-input=false", "-auto-approve", "-var", "github_repository="+s.repo); err != nil {
		return fmt.Errorf("bootstrap: terraform apply: %w", err)
	}
	raw, err := s.output(dir, "terraform", "output", "-json")
	if err != nil {
		return fmt.Errorf("bootstrap: terraform output: %w", err)
	}
	outs := map[string]struct {
		Value any `json:"value"`
	}{}
	if err := json.Unmarshal([]byte(raw), &outs); err != nil {
		return fmt.Errorf("bootstrap: terraform output: %w", err)
	}
	values := map[string]string{}
	for _, v := range azureGitHubVars {
		val, ok := outs[v.output].Value.(string)
		if !ok || val == "" {
			return fmt.Errorf("bootstrap: no output %q — is deploy/%s/terraform/bootstrap the one `w17ctl codegen` writes?", v.output, s.env)
		}
		values[v.variable] = val
	}
	if err := s.keepState(dir, account, key, state); err != nil {
		return err
	}

	// 2. The GitHub environment and its variables.
	s.say("2/4  GitHub environment %s of %s and its variables", s.env, s.repo)
	// Created only when missing: an update would reset the protection rules
	// (required reviewers, the deploy branch) someone set on it.
	if err := s.run(s.root, nil, io.Discard, "gh", "api", "repos/"+s.repo+"/environments/"+s.env); err != nil {
		if err := s.run(s.root, nil, io.Discard, "gh", "api", "--method", "PUT", "repos/"+s.repo+"/environments/"+s.env); err != nil {
			return fmt.Errorf("GitHub environment %s: %w (gh needs admin on %s)", s.env, err, s.repo)
		}
	}
	for _, v := range azureGitHubVars {
		if err := s.run(s.root, nil, io.Discard, "gh", "variable", "set", v.variable, "--env", s.env, "--repo", s.repo, "--body", values[v.variable]); err != nil {
			return fmt.Errorf("GitHub variable %s: %w", v.variable, err)
		}
	}

	// 3. The deploy bot's token. The console issues it on the project's page
	// only (a grant to read the environment's values is given with your
	// password there); it is taken here without echo and never written down.
	s.say("3/4  the deploy bot's token (GitHub secret %s)", fetchTokenSecret)
	have, err := s.output(s.root, "gh", "secret", "list", "--env", s.env, "--repo", s.repo, "--json", "name", "--jq", ".[].name")
	if err != nil {
		return fmt.Errorf("GitHub secrets of %s: %w", s.env, err)
	}
	tokenSet := false
	for _, n := range strings.Fields(have) {
		if n == fetchTokenSecret {
			tokenSet = true
		}
	}
	switch {
	case tokenSet:
		s.say("     set already (to replace it: gh secret set %s --env %s --repo %s)", fetchTokenSecret, s.env, s.repo)
	case s.readToken == nil:
		s.say("     not set, and there is no terminal to ask on. On the project's page in the console, give a deploy-fetch machine account Deploy access to %s and issue its token; then run this again with the token on stdin and --fetch-token-stdin.", s.env)
	default:
		s.say("     On the project's page in the console: a deploy-fetch machine account (create one if there is none) → give it Deploy access to %s → issue its token, and paste it here.", s.env)
		tok, err := s.readToken()
		if err != nil {
			return err
		}
		if tok = strings.TrimSpace(tok); tok == "" {
			return errors.New("no token given")
		}
		if err := s.run(s.root, strings.NewReader(tok), io.Discard, "gh", "secret", "set", fetchTokenSecret, "--env", s.env, "--repo", s.repo); err != nil {
			return fmt.Errorf("GitHub secret %s: %w", fetchTokenSecret, err)
		}
		tokenSet = true
	}

	// 4. The first deploy creates the infrastructure.
	workflow := "w17-deploy-" + s.env + ".yaml"
	if s.deploy && tokenSet {
		s.say("4/4  the first deploy: %s (its infra job creates the infrastructure)", workflow)
		if err := s.run(s.root, nil, nil, "gh", "workflow", "run", workflow, "--repo", s.repo); err != nil {
			return fmt.Errorf("gh workflow run %s: %w (is the workflow pushed to the default branch?)", workflow, err)
		}
	} else {
		s.say("4/4  deploy: gh workflow run %s --repo %s — its first run creates the infrastructure (the infra job).", workflow, s.repo)
	}
	s.say("DNS: each deploy prints the records a public host still lacks (an A record and TXT asuid.<host>) and binds the host, with its certificate, on the first deploy that finds them.")
	return nil
}

// restoreState puts the bootstrap's kept state where terraform reads it.
// Before the first run the storage account does not exist, and there is none.
func (s *azureSetup) restoreState(dir, account, key, state string) error {
	if err := s.run(dir, nil, io.Discard, "az", "storage", "account", "show", "--name", account, "--query", "name", "--output", "tsv"); err != nil {
		return nil // the first run: nothing kept yet
	}
	err := s.run(dir, nil, io.Discard, "az", "storage", "blob", "download", "--auth-mode", "login", "--account-name", account,
		"--container-name", "tfstate", "--name", key, "--file", state, "--no-progress", "--only-show-errors")
	if err == nil {
		return nil
	}
	if _, serr := os.Stat(state); serr == nil {
		s.say("     the kept state could not be read (%v) — using %s", err, state)
		return nil
	}
	return fmt.Errorf("bootstrap: storage account %s exists, but its bootstrap state (tfstate/%s) cannot be read: %w — sign in as someone with Storage Blob Data access to it, or, if a run stopped before keeping it, run again where that run left deploy/%s/terraform/bootstrap/terraform.tfstate", account, key, err, s.env)
}

// keepState uploads the bootstrap's state into its own storage account and
// removes the local copy. The role that lets you write there was assigned by
// this apply and may take a few minutes to spread.
func (s *azureSetup) keepState(dir, account, key, state string) error {
	var err error
	for i := 0; i < 12; i++ {
		if err = s.run(dir, nil, io.Discard, "az", "storage", "blob", "upload", "--auth-mode", "login", "--account-name", account,
			"--container-name", "tfstate", "--name", key, "--file", state, "--overwrite", "--no-progress", "--only-show-errors"); err == nil {
			for _, f := range []string{state, state + ".backup"} {
				_ = os.Remove(f)
			}
			return nil
		}
		if i == 0 {
			s.say("     keeping the state waits for the new storage role to spread (up to 3 minutes)")
		}
		s.sleep(15 * time.Second)
	}
	return fmt.Errorf("bootstrap: keeping its state in %s/tfstate/%s: %w — it is still in %s: run again to keep it", account, key, err, state)
}

// setupAzure is `w17ctl infra setup` for an azure-containerapps environment.
func setupAzure(c *SetupCmd, view *codegenpb.LockView, env *codegenpb.LockInfraEnvironment, root string) error {
	s := &azureSetup{
		run: execRunner, lookPath: exec.LookPath, out: os.Stderr, sleep: time.Sleep,
		root: root, env: c.Env, project: view.GetProject(), subscription: env.GetCloud().GetAccount(), repo: c.Repo, deploy: c.Deploy,
	}
	switch {
	case c.FetchTokenStdin:
		s.readToken = func() (string, error) {
			b, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<16))
			return string(b), err
		}
	case term.IsTerminal(int(os.Stdin.Fd())):
		s.readToken = func() (string, error) {
			fmt.Fprint(os.Stderr, "     token (not echoed): ")
			b, err := term.ReadPassword(int(os.Stdin.Fd()))
			fmt.Fprintln(os.Stderr)
			return string(b), err
		}
	}
	if s.subscription == "" {
		return fmt.Errorf("environment %q names no Azure subscription — `w17ctl infra set targets.%s.account=<subscription id>`", c.Env, env.GetTarget())
	}
	return s.Run()
}
