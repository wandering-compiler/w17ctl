package codegen

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"golang.org/x/mod/semver"
	"gopkg.in/yaml.v3"
)

// codegenMinor is the codegen minor a codegen_version pin generates with: an
// empty pin is v0.1, for good; a release candidate is its minor's.
func codegenMinor(pin string) string {
	if pin == "" {
		return "v0.1"
	}
	v := pin
	if semver.MajorMinor(v) == v || !semver.IsValid(v) {
		v += ".0"
	}
	return semver.MajorMinor(v)
}

// ProjectCodegenLine is the codegen line (`vMAJOR.MINOR`) the project at root
// generates with, read from w17/lock.yaml's codegen_version; "" when there is
// no lock to read or the pin is not a version.
func ProjectCodegenLine(root string) string {
	data, err := os.ReadFile(filepath.Join(root, "w17", "lock.yaml"))
	if err != nil {
		return ""
	}
	var lk struct {
		CodegenVersion string `yaml:"codegen_version"`
	}
	if yaml.Unmarshal(data, &lk) != nil {
		return ""
	}
	line := codegenMinor(lk.CodegenVersion)
	if !semver.IsValid(line) {
		return ""
	}
	return line
}

// refuseSdkOfAnotherLine refuses --sdk-version of another line than the
// project's codegen_version. The SDK and codegen are on one line: code a
// v0.2 engine writes builds only against a v0.2 SDK, and a run that wrote it
// against a v0.3 one would fail in the build, far from the cause. A v0.0.0
// pseudo-version (an SDK commit from before its first release) names no
// line and is not checked; the console refuses a lock whose own pin is off
// its line.
func refuseSdkOfAnotherLine(root, sdkVersion string) error {
	if sdkVersion == "" || semver.MajorMinor(sdkVersion) == "v0.0" {
		return nil
	}
	line := ProjectCodegenLine(root)
	if line == "" {
		return nil // no lock, or a pin that is not a version: the console's refusal
	}
	if got := semver.MajorMinor(sdkVersion); got != line {
		return fmt.Errorf("codegen: --sdk-version %s is on the %s line and the project generates with %s: the SDK and codegen must be on one line — give an SDK of %s, or move the project (`w17ctl codegen-version`)",
			sdkVersion, got, line, line)
	}
	return nil
}

// checkPluginEngines refuses a run whose project installs a plugin written for
// a newer codegen minor than the one the project generates with. A plugin's
// requires_sdk names the SDK it needs, and an SDK minor is generated only by
// the engine of the same minor: an older engine cannot read what the plugin
// relies on and fails somewhere far from the cause — it dropped the plugin's
// preset, and told the project its include names a plugin that ships none.
func checkPluginEngines(root, protoDir, codegenVersion string) error {
	have := codegenMinor(codegenVersion)
	if !semver.IsValid(have) {
		return nil // an invalid pin is the console's refusal to make
	}
	manifests, _ := filepath.Glob(filepath.Join(root, protoDir, "plugins", "*", "plugin.yaml"))
	sort.Strings(manifests)
	for _, path := range manifests {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var m struct {
			Name        string `yaml:"name"`
			Version     string `yaml:"version"`
			RequiresSdk string `yaml:"requires_sdk"`
		}
		if yaml.Unmarshal(data, &m) != nil || !semver.IsValid(m.RequiresSdk) {
			continue
		}
		need := semver.MajorMinor(m.RequiresSdk)
		if semver.Compare(need, have) <= 0 {
			continue
		}
		pin := fmt.Sprintf("codegen_version %q", codegenVersion)
		if codegenVersion == "" {
			pin = "no codegen_version, which means v0.1"
		}
		return fmt.Errorf("codegen: plugin %s %s needs SDK %s, which only the %s codegen engine generates — this project generates with %s (w17/lock.yaml pins %s)\n"+
			"  fix: move the project with `w17ctl codegen-version %s`, then `w17ctl sdk update`; or keep a version of %s written for %s",
			m.Name, m.Version, m.RequiresSdk, need, have, pin, need, m.Name, have)
	}
	return nil
}
