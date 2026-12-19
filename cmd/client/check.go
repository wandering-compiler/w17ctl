package client

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/wandering-compiler/w17ctl/internal/core"
)

// CheckCmd is `w17ctl client check`.
type CheckCmd struct {
	Env    string        `name:"env" required:"" help:"The deployed environment whose clients to check (environments.<env> in w17/infra.yaml)."`
	Ref    string        `name:"ref" placeholder:"BRANCH" help:"The branch whose copy of the workflow runs. Default: the branch checked out."`
	NoWait bool          `name:"no-wait" help:"Start the check and print where it runs; do not wait for it."`
	Wait   time.Duration `name:"timeout" default:"15m" help:"How long to wait for the check (it queues behind a deploy of the same environment)."`
}

// checkStep is the step of the workflow whose log is the report.
const checkStep = "the egress client checks of the live colour"

// checkWorkflow is the workflow `w17ctl codegen` writes for an environment
// whose binaries serve egress clients (infra/swarm CheckClientsWorkflow).
func checkWorkflow(env string) string { return "w17-check-clients-" + env + ".yaml" }

// gh runs the GitHub CLI in dir and returns its stdout; a seam for tests.
var gh = func(dir string, stdout io.Writer, args ...string) error {
	cmd := exec.Command("gh", args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, stdout, os.Stderr
	return cmd.Run()
}

// now is the clock the run is looked up by; a seam for tests.
var now = time.Now

// pollEvery is how often the dispatched run is looked for.
var pollEvery = 2 * time.Second

func (c *CheckCmd) Help() string {
	return `Asks the deployed environment to check its egress clients: each service that serves them
proves, with the values it runs with, that each client is configured — the DSN parses, the host
resolves, TLS handshakes, the vendor accepts the credential (or what the client's --check says).
The vendors are contacted from where the clients run, so the check runs THERE, never here and
never in CI.

It starts the environment's "Check clients <env>" workflow (.github/workflows/
w17-check-clients-<env>.yaml, which codegen writes for a swarm environment of a project on
codegen v0.3 with an egress client) through the GitHub CLI, waits for it and prints the report.
That workflow reaches the server the way the deploy workflow does, with the environment's own
secrets; this machine needs no access to it — only gh, logged in to the repository.

Exit status: 0 every client OK; 1 a client FAILED (the report names the client, the environment
and what failed) or the check could not run; 3 none failed, but a vendor did not answer in a way
that tells (UNAVAILABLE). Every deploy runs the same checks before traffic moves to the new
version: a FAILED one stops the deploy, an UNAVAILABLE one is reported.`
}

func (c *CheckCmd) Run() error {
	if !nameRE.MatchString(strings.ReplaceAll(c.Env, "-", "_")) {
		return fmt.Errorf("client check: --env %q is not an environment name", c.Env)
	}
	root, err := core.FindProjectRoot()
	if err != nil {
		return fmt.Errorf("client check: %w", err)
	}
	repo := repoRoot(root)
	if repo == "" {
		return errors.New("client check: the project is not in a git repository — the check runs as its GitHub workflow")
	}
	wf := checkWorkflow(c.Env)
	if _, err := os.Stat(filepath.Join(repo, ".github", "workflows", wf)); err != nil {
		return fmt.Errorf("client check: no .github/workflows/%s — `w17ctl codegen` writes it for a swarm environment of a project on codegen v0.3 that has an egress client (proto/clients/); commit and push it, then run this again", wf)
	}
	ref := c.Ref
	if ref == "" {
		var out bytes.Buffer
		cmd := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD")
		cmd.Dir, cmd.Stdout = repo, &out
		if err := cmd.Run(); err != nil || strings.TrimSpace(out.String()) == "HEAD" {
			return errors.New("client check: no branch is checked out — name the one whose workflow runs with --ref")
		}
		ref = strings.TrimSpace(out.String())
	}
	started := now().UTC().Add(-time.Minute) // the runner's clock against this one
	if err := gh(repo, io.Discard, "workflow", "run", wf, "--ref", ref); err != nil {
		return fmt.Errorf("client check: starting %s on %s (gh workflow run): %w", wf, ref, err)
	}
	run, err := findRun(repo, wf, started, c.Wait)
	if err != nil {
		return fmt.Errorf("client check: %w", err)
	}
	fmt.Fprintf(core.Stdout, "checking the egress clients of %s: %s\n", c.Env, run.URL)
	if c.NoWait {
		return nil
	}
	// watch's own exit status is the run's; the verdict is read off the run.
	_ = gh(repo, io.Discard, "run", "watch", fmt.Sprint(run.ID), "--interval", "5")
	var logs bytes.Buffer
	if err := gh(repo, &logs, "run", "view", fmt.Sprint(run.ID), "--log"); err != nil {
		return fmt.Errorf("client check: reading the run's log (gh run view --log): %w", err)
	}
	report := checkReport(logs.String())
	if report != "" {
		fmt.Fprint(core.Stdout, report)
	}
	var view bytes.Buffer
	if err := gh(repo, &view, "run", "view", fmt.Sprint(run.ID), "--json", "conclusion"); err != nil {
		return fmt.Errorf("client check: %w", err)
	}
	var v struct{ Conclusion string }
	_ = json.Unmarshal(view.Bytes(), &v)
	switch {
	case v.Conclusion != "success":
		return &ExitError{Code: 1, Msg: fmt.Sprintf("client check: the check of %s ended %q — %s", c.Env, v.Conclusion, run.URL)}
	case strings.Contains(report, "UNAVAILABLE"):
		return &ExitError{Code: 3, Msg: fmt.Sprintf("client check: a vendor of %s did not answer in a way that tells (UNAVAILABLE) — run it again later", c.Env)}
	}
	fmt.Fprintf(core.Stdout, "every egress client of %s is configured\n", c.Env)
	return nil
}

// ExitError ends w17ctl with Code after printing Msg.
type ExitError struct {
	Code int
	Msg  string
}

func (e *ExitError) Error() string { return e.Msg }

// ExitCode is the process's exit status.
func (e *ExitError) ExitCode() int { return e.Code }

type ghRun struct {
	ID        int64     `json:"databaseId"`
	URL       string    `json:"url"`
	CreatedAt time.Time `json:"createdAt"`
}

// findRun is the run of wf dispatched at or after since: gh workflow run
// answers before the run exists, and names none.
func findRun(repo, wf string, since time.Time, limit time.Duration) (ghRun, error) {
	deadline := now().Add(min(limit, 2*time.Minute))
	for {
		var out bytes.Buffer
		if err := gh(repo, &out, "run", "list", "--workflow", wf, "--event", "workflow_dispatch", "--limit", "5",
			"--json", "databaseId,url,createdAt"); err != nil {
			return ghRun{}, fmt.Errorf("finding the run of %s (gh run list): %w", wf, err)
		}
		var runs []ghRun
		if err := json.Unmarshal(out.Bytes(), &runs); err != nil {
			return ghRun{}, fmt.Errorf("gh run list: %w", err)
		}
		for _, r := range runs {
			if !r.CreatedAt.Before(since) {
				return r, nil
			}
		}
		if now().After(deadline) {
			return ghRun{}, fmt.Errorf("the run of %s did not appear — see the repository's Actions page", wf)
		}
		time.Sleep(pollEvery)
	}
}

// checkReport is the check step's lines of a run's log (`gh run view
// --log`: job, step, timestamp and text, tab-separated), the timestamps
// dropped.
func checkReport(log string) string {
	var b strings.Builder
	for _, l := range strings.Split(log, "\n") {
		parts := strings.SplitN(l, "\t", 3)
		if len(parts) != 3 || parts[1] != checkStep {
			continue
		}
		text := parts[2]
		if i := strings.IndexByte(text, ' '); i > 0 && strings.Contains(text[:i], "T") && strings.HasSuffix(text[:i], "Z") {
			text = text[i+1:]
		}
		b.WriteString(text + "\n")
	}
	return b.String()
}

// repoRoot is the nearest directory at or above root holding .git; "" for
// none.
func repoRoot(root string) string {
	abs, err := filepath.Abs(root)
	if err != nil {
		return ""
	}
	for d := abs; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d
		}
		if filepath.Dir(d) == d {
			return ""
		}
	}
}
