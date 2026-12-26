package codegen

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// pipelinePinRe finds the w17ctl version a generated pipeline installs: the
// installer line every provider's template writes (generator.InstallCommand).
var pipelinePinRe = regexp.MustCompile(`install\.sh \| sh -s -- --version (v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.]+)?) `)

// pipelineFiles are where the CI providers' generated pipelines live, relative
// to the project root (generator.Render's paths) and the infra target's
// workflows beside them.
var pipelineFiles = []string{
	".gitlab-ci.yml", "azure-pipelines.yml", "bitbucket-pipelines.yml",
	".circleci/config.yml", "Jenkinsfile",
}

// ciPinVersion is the w17ctl version a codegen run asks the generated
// pipelines to install, and a note when it is not this binary's own.
//
// The pipelines install the client the developer ran, so a CI run reproduces
// what they did. Two cases are the exception, because they would move the
// project's CI and its production deploy onto another w17ctl in three
// regenerated workflow files that read as routine in review:
//
//   - a prerelease: an rc of the next minor run on a project whose lock is on
//     a released line (a check that the project still builds, or a stray
//     install);
//   - a release of another line than the lock's codegen_version: w17ctl
//     v0.3.0 run on a project still on codegen v0.2. The project moves with
//     `w17ctl update --all`, never as a side effect of a regeneration.
//
// Then the pipelines keep the version they pin. With none to keep they take
// the lock's sdk_version when it is a release of the project's line, else the
// newest release (an empty version). A lock pinned to a release candidate
// takes the running client as before.
func ciPinVersion(root, codegenVersion, sdkVersion, self string) (version, note string) {
	if self == "" || isPrerelease(codegenVersion) {
		return self, ""
	}
	var why string
	switch {
	case isPrerelease(self):
		why = "this w17ctl (" + self + ") is a prerelease, and the project is on codegen " + orNone(codegenVersion) + ", not on a release candidate"
	case lineOf(self) != lineOf(codegenVersion):
		why = "this w17ctl (" + self + ") is of another line than the project's codegen " + orNone(codegenVersion) + " (`w17ctl update --all` moves the project)"
	default:
		return self, ""
	}
	if kept := pinnedPipelineVersion(root); kept != "" && !isPrerelease(kept) {
		return kept, "codegen: the pipelines keep w17ctl " + kept + ": " + why
	}
	if sdkVersion != "" && !isPrerelease(sdkVersion) && lineOf(sdkVersion) == lineOf(codegenVersion) {
		return sdkVersion, "codegen: the pipelines install w17ctl " + sdkVersion + " (the lock's sdk_version): " + why
	}
	return "", "codegen: the pipelines install the newest w17ctl release: " + why
}

// lineOf is the release line of a version or a codegen_version: "v0.2" for
// v0.2.5, v0.2 and v0.2.6-rc.1; "v0.1" for none (a lock without a pin).
func lineOf(v string) string {
	if v == "" {
		return "v0.1"
	}
	v, _, _ = strings.Cut(v, "-")
	parts := strings.SplitN(v, ".", 3)
	if len(parts) < 2 {
		return v
	}
	return parts[0] + "." + parts[1]
}

// isPrerelease reports whether v is a semver prerelease (v0.3.0-rc.3).
func isPrerelease(v string) bool { return strings.Contains(v, "-") }

func orNone(v string) string {
	if v == "" {
		return "v0.1 (no codegen_version)"
	}
	return v
}

// pinnedPipelineVersion is the w17ctl version the project's generated
// pipelines install today: the first installer line found, or "".
func pinnedPipelineVersion(root string) string {
	var files []string
	for _, rel := range pipelineFiles {
		files = append(files, filepath.Join(root, rel))
	}
	wf := filepath.Join(root, ".github", "workflows")
	_ = filepath.WalkDir(wf, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && (strings.HasSuffix(path, ".yml") || strings.HasSuffix(path, ".yaml")) {
			files = append(files, path)
		}
		return nil
	})
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		if m := pipelinePinRe.FindSubmatch(b); m != nil {
			return string(m[1])
		}
	}
	return ""
}
