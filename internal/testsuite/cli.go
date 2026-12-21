package testsuite

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// The suite's CLI scenarios (tests/cli/, tests/schedule/) run the project's
// generated CLI the way a deployment runs it: the bundle's own binary,
// `<binary> cli <command> …`, in a one-off container of the bundle's image
// with the bundle's environment, mounts and network — what a scheduled job
// is on every target. The CLI dials the private backends, so it cannot be
// reached from the host the runner runs on; the run hands the runner the
// command that starts such a container on THIS run's stack, as
// W17_E2E_CLI (runner.CLIConfig):
//
//	docker compose -f … -p <this run's project> --project-directory <root> run --rm --no-deps -T
//
// `run`, not `exec`: a job is a container of its own, it does not borrow a
// serving replica's process, and needs no right to enter one. `--rm` removes
// it, `--no-deps` starts nothing else, and the project name confines it to
// this run's stack — it never touches a container of another project. The
// runner appends [-e <PREFIX>_TOKEN] <service> cli <command> <args>.

// cliScenariosFile is the runner file that holds its CLI callers. A runner
// without it runs no CLI scenario.
const cliScenariosFile = "cli_gen_test.go"

// cliConfig is the runner's W17_E2E_CLI for this run, or nil when the runner
// has no CLI scenario or no service of the stack carries a domain's CLI.
func cliConfig(runnerDir string, files []string, project, root string) []string {
	if _, err := os.Stat(filepath.Join(runnerDir, cliScenariosFile)); err != nil {
		return nil
	}
	all := mergedServices(files, root)
	services := cliServiceMap(all)
	if len(services) == 0 {
		return nil
	}
	execArgs := []string{"docker", "compose"}
	for _, f := range files {
		execArgs = append(execArgs, "-f", f)
	}
	execArgs = append(execArgs, "-p", project, "--project-directory", root, "run", "--rm", "--no-deps", "-T")
	b, err := json.Marshal(struct {
		Exec     []string          `json:"exec"`
		Services map[string]string `json:"services"`
		Storage  map[string]string `json:"storage,omitempty"`
	}{execArgs, services, storageServiceMap(all, services)})
	if err != nil {
		return nil
	}
	return e2eVar("E2E_CLI", string(b))
}

// requireCLI refuses a --transport that names cli or schedule when the run
// cannot run the CLI (its suite has no CLI scenario, or no service of the
// stack carries a domain's CLI): it would run zero of them and pass.
func requireCLI(transport string, cliEnv []string) error {
	if cliEnv != nil {
		return nil
	}
	for _, t := range strings.Split(transport, ",") {
		if t = strings.TrimSpace(t); t == "cli" || t == "schedule" {
			return fmt.Errorf("--transport=%s: this run cannot run the CLI — the suite has no CLI scenario (%s), or no service of the stack reads a <DOMAIN>_GATEWAY_LISTEN_ADDR, so nothing carries a domain's CLI; leave %s out of --transport", transport, cliScenariosFile, t)
		}
	}
	return nil
}

// storageServiceMap maps each domain of cli to the service that runs its
// standalone storage tier, `<domain>-storage`, where the stack has one: the
// file GC (`<binary> gc`) runs there. A domain whose storage tier is folded
// into a composed binary has none, and the runner runs `gc` on its CLI
// service — the composed binary.
func storageServiceMap(services map[string]composeService, cli map[string]string) map[string]string {
	out := map[string]string{}
	for d := range cli {
		name := strings.ReplaceAll(d, "_", "-") + "-storage"
		if _, ok := services[name]; ok {
			out[d] = name
		}
	}
	return out
}

// mergedServices is the stack's merged service configuration (nil when
// compose cannot render it).
func mergedServices(files []string, root string) map[string]composeService {
	args := []string{"compose"}
	for _, f := range files {
		args = append(args, "-f", f)
	}
	args = append(args, "--project-directory", root, "config", "--format", "json")
	out, err := outputCmd(exec.Command("docker", args...))
	if err != nil {
		return nil
	}
	var cfg struct {
		Services map[string]composeService `json:"services"`
	}
	if json.Unmarshal(out, &cfg) != nil {
		return nil
	}
	return cfg.Services
}

// cliServiceMap maps each domain to the service whose image carries its CLI:
// the one that reads <DOMAIN>_GATEWAY_LISTEN_ADDR — the domain's gateway, or
// the composed binary that absorbs it (the in-bundle CLI is the gateway's).
// Where two serve one domain (an audience per gateway), the first by name.
func cliServiceMap(services map[string]composeService) map[string]string {
	out := map[string]string{}
	names := make([]string, 0, len(services))
	for name := range services {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		for k := range services[name].Environment {
			if m := gatewayListenRe.FindStringSubmatch(k); m != nil {
				d := strings.ToLower(m[1])
				if _, taken := out[d]; !taken {
					out[d] = name
				}
			}
		}
	}
	return out
}
