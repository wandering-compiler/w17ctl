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
	region, target                         string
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

// subjectRepo is the repository part of a subject prefix GitHub returns:
// owner/name, or owner@<id>/name@<id>.
var subjectRepo = regexp.MustCompile(`^repo:([\w.-]+(?:@\d+)?/[\w.-]+(?:@\d+)?)$`)

// oidcRepository is the repository as the subject of its GitHub Actions tokens
// names it, which is what the deploy identity trusts. A repository created,
// renamed or transferred after 15 July 2026, or opted in, has its owner's and
// its own id in it (owner@<id>/name@<id>); only GitHub knows which.
func (s *azureSetup) oidcRepository() (string, error) {
	path := "repos/" + s.repo + "/actions/oidc/customization/sub"
	raw, err := s.output(s.root, "gh", "api", path)
	if err != nil {
		return "", fmt.Errorf("the subject of the repository's GitHub Actions tokens (gh api %s): %w", path, err)
	}
	var c struct {
		UseDefault bool     `json:"use_default"`
		Keys       []string `json:"include_claim_keys"`
		Immutable  bool     `json:"use_immutable_subject"`
		Prefix     string   `json:"sub_claim_prefix"`
	}
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return "", fmt.Errorf("the subject of the repository's GitHub Actions tokens (gh api %s): %w", path, err)
	}
	// repo, context is the default template spelled out.
	if !c.UseDefault && strings.Join(c.Keys, ",") != "repo,context" {
		return "", fmt.Errorf("%s has its own subject template for GitHub Actions tokens (gh api %s), and the deploy identity trusts the default one, repo:<repository>:environment:%s — set use_default back to true there", s.repo, path, s.env)
	}
	if c.Prefix == "" && !c.Immutable {
		return s.repo, nil
	}
	m := subjectRepo.FindStringSubmatch(c.Prefix)
	if m == nil {
		return "", fmt.Errorf("gh api %s: sub_claim_prefix %q is not repo:<owner>/<name>", path, c.Prefix)
	}
	return m[1], nil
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
	if err := s.checkRights(); err != nil {
		return err
	}
	if err := s.checkRegion(); err != nil {
		return err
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

	subject, err := s.oidcRepository()
	if err != nil {
		return err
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
	if err := s.run(dir, nil, nil, "terraform", "apply", "-input=false", "-auto-approve", "-var", "github_repository="+subject); err != nil {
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
	// list, not show: before the first run there is no account, and show
	// prints that as an ERROR the person reads as the setup failing.
	if found, err := s.output(dir, "az", "storage", "account", "list", "--query", "[?name=='"+account+"'].name", "--output", "tsv"); err != nil || found == "" {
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
		region: env.GetCloud().GetRegion(), target: env.GetTarget(),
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
		return fmt.Errorf("environment %q names no Azure subscription — `w17ctl infra set targets.%s.cloud.account=<subscription id>`", c.Env, env.GetTarget())
	}
	return s.Run()
}

// checkRights refuses, before anything is created, a person who cannot finish
// the bootstrap: it gives the deploy identity Owner on the subscription, which
// only an Owner or User Access Administrator WITHOUT a condition may assign.
// The portal's "Allow user to assign all roles except privileged
// administrator roles" condition excludes Owner, and the bootstrap used to
// stop half way on it (403 on the role assignment, the rest created). The
// resources themselves need Owner or Contributor. A list that cannot be read
// is a warning: the bootstrap then says what it lacks itself.
func (s *azureSetup) checkRights() error {
	who, err := s.output(s.root, "az", "ad", "signed-in-user", "show", "--query", "id", "--output", "tsv")
	if err != nil || who == "" {
		// A service principal: az account show names its app id.
		if who, err = s.output(s.root, "az", "account", "show", "--query", "user.name", "--output", "tsv"); err != nil || who == "" {
			s.say("     warning: could not tell who is signed in to az, so the rights are not checked up front")
			return nil
		}
	}
	raw, err := s.output(s.root, "az", "role", "assignment", "list", "--assignee", who, "--scope", "/subscriptions/"+s.subscription,
		"--include-inherited", "--include-groups", "--query", "[].{role:roleDefinitionName,condition:condition}", "--output", "json")
	var roles []struct {
		Role      string  `json:"role"`
		Condition *string `json:"condition"`
	}
	if err != nil || json.Unmarshal([]byte(raw), &roles) != nil {
		s.say("     warning: your role assignments on subscription %s could not be read, so the rights are not checked up front", s.subscription)
		return nil
	}
	assign, create, conditioned := false, false, ""
	for _, r := range roles {
		cond := r.Condition != nil && strings.TrimSpace(*r.Condition) != ""
		switch r.Role {
		case "Owner", "User Access Administrator":
			if cond {
				conditioned = r.Role
			} else {
				assign = true
			}
		}
		if r.Role == "Owner" || r.Role == "Contributor" {
			create = true
		}
	}
	switch {
	case !assign && conditioned != "":
		return fmt.Errorf("your %s role on subscription %s carries a condition (such as \"Allow user to assign all roles except privileged administrator roles\"), and the bootstrap gives the deploy identity Owner, which that condition forbids — nothing was created.\n"+
			"  fix: have your %s assignment changed to one without a condition (Subscription → Access control (IAM) → Role assignments → your %s → Condition: none), or run the setup as someone who has Owner or User Access Administrator without one", conditioned, s.subscription, conditioned, conditioned)
	case !assign:
		return fmt.Errorf("you have neither Owner nor User Access Administrator on subscription %s, and the bootstrap gives the deploy identity Owner — nothing was created.\n"+
			"  fix: get Owner on the subscription, without a condition, or run the setup as someone who has it", s.subscription)
	case !create:
		return fmt.Errorf("you may assign roles on subscription %s but not create resources (no Owner or Contributor) — nothing was created.\n"+
			"  fix: get Owner on the subscription, or Contributor beside User Access Administrator", s.subscription)
	}
	return nil
}

// pgCapabilitiesAPI is the api-version of PostgreSQL Flexible Server's
// location capabilities: restricted, geoBackupSupported, the versions.
const pgCapabilitiesAPI = "2024-08-01"

var (
	pgServerRE    = regexp.MustCompile(`resource "azurerm_postgresql_flexible_server"`)
	pgVersionRE   = regexp.MustCompile(`(?m)^\s*version\s*=\s*"(\d+)"`)
	pgGeoBackupRE = regexp.MustCompile(`(?m)^\s*geo_redundant_backup_enabled\s*=\s*true\b`)
)

// pgCapability is what checkRegion reads of a location's capabilities. Azure
// writes its flags as "Enabled"/"Disabled"; a boolean is read too.
type pgCapability struct {
	Restricted         any    `json:"restricted"`
	Reason             string `json:"reason"`
	GeoBackupSupported any    `json:"geoBackupSupported"`
	Versions           []struct {
		Name string `json:"name"`
	} `json:"supportedServerVersions"`
}

func pgFlag(v any) (set, known bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case string:
		return strings.EqualFold(x, "Enabled") || strings.EqualFold(x, "true"), x != ""
	}
	return false, false
}

// pgCapabilities asks Azure what PostgreSQL Flexible Server offers the
// subscription in region; ok is false when the answer cannot be read.
func (s *azureSetup) pgCapabilities(region string) (pgCapability, bool) {
	raw, err := s.output(s.root, "az", "rest", "--method", "get", "--url",
		"https://management.azure.com/subscriptions/"+s.subscription+"/providers/Microsoft.DBforPostgreSQL/locations/"+region+"/capabilities?api-version="+pgCapabilitiesAPI)
	var resp struct {
		Value []pgCapability `json:"value"`
	}
	if err != nil || json.Unmarshal([]byte(raw), &resp) != nil || len(resp.Value) == 0 {
		return pgCapability{}, false
	}
	c := resp.Value[0]
	for _, v := range resp.Value[1:] {
		if r, _ := pgFlag(v.Restricted); r {
			c.Restricted, c.Reason = v.Restricted, v.Reason
		}
		c.Versions = append(c.Versions, v.Versions...)
	}
	return c, true
}

// checkRegion refuses, before anything is created, a region where the
// environment's PostgreSQL cannot be created for this subscription. Azure
// closes regions per subscription ("Provisioning is restricted in this
// region"), and the first apply used to stop 20 minutes in with "The value of
// the 'Version' should be in: []". It names the open regions of the same
// geography. An answer that cannot be read is a warning.
func (s *azureSetup) checkRegion() error {
	db, err := os.ReadFile(filepath.Join(s.root, "deploy", s.env, "terraform", "database.tf"))
	if err != nil || !pgServerRE.Match(db) || s.region == "" {
		return nil // no PostgreSQL server here, or no tree yet (the setup says so next)
	}
	version := ""
	if m := pgVersionRE.FindSubmatch(db); m != nil {
		version = string(m[1])
	}
	geo := pgGeoBackupRE.Match(db)
	c, ok := s.pgCapabilities(s.region)
	if !ok {
		s.say("     warning: could not read what PostgreSQL offers subscription %s in %s, so the region is not checked up front", s.subscription, s.region)
		return nil
	}
	fix := fmt.Sprintf("  fix: choose another region (`w17ctl infra set targets.%s.cloud.region=<region>`, then `w17ctl codegen`) and run the setup again", s.target)
	if r, _ := pgFlag(c.Restricted); r {
		reason := strings.TrimSpace(c.Reason)
		if reason == "" {
			reason = "provisioning is restricted in this region"
		}
		return fmt.Errorf("PostgreSQL Flexible Server is closed to subscription %s in %s: %s — nothing was created.\n%s%s", s.subscription, s.region, reason, s.openRegions(version, geo), fix)
	}
	if version != "" && len(c.Versions) > 0 {
		found := false
		for _, v := range c.Versions {
			found = found || v.Name == version
		}
		if !found {
			var names []string
			for _, v := range c.Versions {
				names = append(names, v.Name)
			}
			return fmt.Errorf("PostgreSQL %s is not offered in %s (offered: %s) — nothing was created.\n%s%s", version, s.region, strings.Join(names, ", "), s.openRegions(version, geo), fix)
		}
	}
	if g, known := pgFlag(c.GeoBackupSupported); geo && known && !g {
		return fmt.Errorf("%s has no geo-redundant backup for PostgreSQL, and the environment asks for it (database.backup.geo_redundant) — nothing was created.\n%s"+
			"  fix: choose another region, or turn database.backup.geo_redundant off, and run the setup again", s.region, s.openRegions(version, geo))
	}
	return nil
}

// openRegions lists the regions of region's geography where the environment's
// PostgreSQL can be created, as a line for a refusal ("" when none is found).
func (s *azureSetup) openRegions(version string, geo bool) string {
	group, err := s.output(s.root, "az", "account", "list-locations", "--query", "[?name=='"+s.region+"'].metadata.geographyGroup | [0]", "--output", "tsv")
	if err != nil || group == "" {
		return ""
	}
	list, err := s.output(s.root, "az", "account", "list-locations", "--query", "[?metadata.regionType=='Physical' && metadata.geographyGroup=='"+group+"'].name", "--output", "tsv")
	if err != nil {
		return ""
	}
	var open []string
	for _, r := range strings.Fields(list) {
		if r == s.region {
			continue
		}
		c, ok := s.pgCapabilities(r)
		if !ok {
			continue
		}
		if restricted, _ := pgFlag(c.Restricted); restricted {
			continue
		}
		if g, known := pgFlag(c.GeoBackupSupported); geo && known && !g {
			continue
		}
		offered := version == "" || len(c.Versions) == 0
		for _, v := range c.Versions {
			offered = offered || v.Name == version
		}
		if offered {
			open = append(open, r)
		}
	}
	if len(open) == 0 {
		return ""
	}
	return fmt.Sprintf("  open to this subscription in %s: %s\n", group, strings.Join(open, ", "))
}
