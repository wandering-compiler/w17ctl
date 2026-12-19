package testsuite

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// secretsEnvPrefix names the environment variable that carries a bundle's
// `.secrets` into a run that has no such file: W17_E2E_SECRETS_<SERVICE>, the
// service directory's name upper-cased with `-` as `_`
// (`app-server` → W17_E2E_SECRETS_APP_SERVER), holding the file's dotenv
// lines.
//
// A CI runner checks the repository out without `.secrets` (it is
// gitignored), so a suite that calls a vendor's sandbox through an egress
// client had no way to get its DSN into the stack: compose loads the bundle's
// `.secrets` with required:false and the value stayed empty. Editing the
// generated workflow to write the file is undone by the next codegen. The
// generated CI hands this variable from a repository secret of the same name,
// and any other CI passes its variables as environment anyway.
const secretsEnvPrefix = "W17_E2E_SECRETS_" //nolint:gosec // G101: the name of an environment variable, not a credential.

// seedSecretsFromEnv writes `<servicesDir>/<svc>/.secrets` for every bundle
// that declares secrets (it has `.secrets.example`), has no `.secrets` yet,
// and whose W17_E2E_SECRETS_<SVC> is set. A `.secrets` already there is the
// developer's own and is never touched. It returns the files it wrote, which
// the caller removes when the run ends: they hold what the variable held and
// are nobody's to keep.
func seedSecretsFromEnv(servicesDir string, getenv func(string) string) ([]string, error) {
	examples, err := filepath.Glob(filepath.Join(servicesDir, "*", ".secrets.example"))
	if err != nil {
		return nil, err
	}
	sort.Strings(examples)
	var wrote []string
	for _, ex := range examples {
		dir := filepath.Dir(ex)
		name := secretsEnvName(filepath.Base(dir))
		val := getenv(name)
		if val == "" {
			continue
		}
		target := filepath.Join(dir, ".secrets")
		if _, err := os.Lstat(target); err == nil {
			continue
		}
		body := strings.ReplaceAll(val, "\r", "")
		if !strings.HasSuffix(body, "\n") {
			body += "\n"
		}
		if err := os.WriteFile(target, []byte(body), 0o600); err != nil {
			removeAll(wrote)
			return nil, fmt.Errorf("writing %s from %s: %w", target, name, err)
		}
		wrote = append(wrote, target)
	}
	return wrote, nil
}

// secretsEnvName is the variable seedSecretsFromEnv reads for a service
// directory.
func secretsEnvName(svc string) string {
	return secretsEnvPrefix + strings.ToUpper(strings.ReplaceAll(svc, "-", "_"))
}

func removeAll(paths []string) {
	for _, p := range paths {
		_ = os.Remove(p)
	}
}
