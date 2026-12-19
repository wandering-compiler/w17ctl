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
// what they did. A prerelease is the exception: an rc of the next minor run on
// a project whose lock is on a released line (a check that the project still
// builds, or a stray install) would otherwise move the project's CI and its
// production deploy onto the prerelease, in three regenerated workflow files
// that read as routine in review. Then the pipelines keep the version they
// pin; with none to keep, they install the newest release (an empty version).
// A lock pinned to a release candidate takes the rc as before.
func ciPinVersion(root, codegenVersion, self string) (version, note string) {
	if !isPrerelease(self) || isPrerelease(codegenVersion) {
		return self, ""
	}
	if kept := pinnedPipelineVersion(root); kept != "" && !isPrerelease(kept) {
		return kept, "codegen: the pipelines keep w17ctl " + kept + ": this w17ctl (" + self +
			") is a prerelease, and the project is on codegen " + orNone(codegenVersion) +
			", not on a release candidate"
	}
	return "", "codegen: the pipelines install the newest w17ctl release: this w17ctl (" + self +
		") is a prerelease, and the project is on codegen " + orNone(codegenVersion) + ", not on a release candidate"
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
