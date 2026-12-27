package codegen

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
	"github.com/wandering-compiler/sdk/go/tooling/goprojection"
	"github.com/wandering-compiler/sdk/go/tooling/i18nextract"

	"github.com/wandering-compiler/w17ctl/internal/pysdk"
	"github.com/wandering-compiler/w17ctl/internal/rssdk"
	"github.com/wandering-compiler/w17ctl/internal/tssdk"
)

// The sentences of a business tier written in Python, TypeScript or Rust.
//
// A Go handler's sentences reach the translation catalogs through its
// projection (readGenGoFiles). The other languages' SDKs each ship an
// extractor, written in that language, that reads the sentences out of the
// tier's code and prints a w17-i18n-extract/1 catalog. It runs here, on the
// developer's machine, in a container built from the SDK at the version the
// project pins (the version the tier's own image installs), so nothing beyond
// Docker is needed on the machine and the code never leaves it.
//
// What goes to the console is a projection with nothing in it but those
// sentences (goprojection.Msgids), at `<genDir>/domains/<domain>/w17msgids/
// <language>.go`: the console's harvest reads it as it reads a Go handler's,
// and its other readers find nothing in it to act on.

// extractLanguage is how one SDK's extractor is built and run.
type extractLanguage struct {
	name string
	// sdkDir is the SDK's directory in a wandering-compiler checkout, the
	// build context under co-development.
	sdkDir string
	// dockerfile renders the image that runs the extractor: from the SDK at
	// version, or from the build context (codev).
	dockerfile func(version string, codev bool) string
}

var extractLanguages = map[string]extractLanguage{
	"python": {
		name:   "python",
		sdkDir: "sdk/py",
		dockerfile: func(version string, codev bool) string {
			var b strings.Builder
			fmt.Fprintf(&b, "FROM %s\n", pysdk.Image)
			b.WriteString("ENV PIP_NO_CACHE_DIR=1 PIP_DISABLE_PIP_VERSION_CHECK=1 PYTHONDONTWRITEBYTECODE=1\n")
			if codev {
				b.WriteString("COPY . /opt/w17-sdk-py/\nRUN pip install /opt/w17-sdk-py\n")
			} else {
				b.WriteString("RUN apt-get update && apt-get install -y --no-install-recommends git && rm -rf /var/lib/apt/lists/*\n")
				fmt.Fprintf(&b, "RUN pip install %q\n", pysdk.PipSpec(version))
			}
			b.WriteString(`ENTRYPOINT ["python", "-m", "w17_business", "extract"]` + "\n")
			return b.String()
		},
	},
	"typescript": {
		name:   "typescript",
		sdkDir: "sdk/" + tssdk.Dir,
		dockerfile: func(version string, codev bool) string {
			var b strings.Builder
			fmt.Fprintf(&b, "FROM %s\n", tssdk.NodeImage)
			b.WriteString("ENV NPM_CONFIG_UPDATE_NOTIFIER=false NPM_CONFIG_FUND=false NPM_CONFIG_AUDIT=false\n")
			if codev {
				fmt.Fprintf(&b, "COPY . /src/sdk/%s/\n", tssdk.Dir)
			} else {
				b.WriteString("RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates && rm -rf /var/lib/apt/lists/*\n")
				fmt.Fprintf(&b, "%s\n", tssdk.ArgLine(version))
				b.WriteString("WORKDIR /src/sdk\n")
				fmt.Fprintf(&b, "RUN git init -q . && git remote add origin %s \\\n", tssdk.Repo)
				fmt.Fprintf(&b, "    && if git fetch -q --depth 1 origin \"${%s}\" 2>/dev/null; then git checkout -q FETCH_HEAD; \\\n", tssdk.RefArg)
				b.WriteString("       else git fetch -q origin '+refs/heads/*:refs/remotes/origin/*' '+refs/pull/*/head:refs/remotes/origin/pr/*' \\\n")
				fmt.Fprintf(&b, "         && git checkout -q \"${%s}\"; fi\n", tssdk.RefArg)
			}
			fmt.Fprintf(&b, "WORKDIR /src/sdk/%s\n", tssdk.Dir)
			b.WriteString("RUN rm -rf dist node_modules && npm ci && npm run build\n")
			fmt.Fprintf(&b, `ENTRYPOINT ["node", "/src/sdk/%s/%s", "extract"]`+"\n", tssdk.Dir, tssdk.Main)
			return b.String()
		},
	},
	"rust": {
		name:   "rust",
		sdkDir: "sdk/" + rssdk.Dir,
		dockerfile: func(version string, codev bool) string {
			var b strings.Builder
			fmt.Fprintf(&b, "FROM %s\n", rssdk.BuildImage)
			if codev {
				// A checkout's SDK changes, and each change compiled every crate
				// again (three minutes). The cache mounts keep the crates between
				// builds and out of the image; the parser reads a few files, so it
				// is compiled fast rather than to run fast. Every checkout is
				// copied to the same path and cargo compares modification times,
				// so the sources are touched: another checkout's older files
				// would pass for the ones built last. One build holds the target
				// directory at a time, from the touch to the install.
				fmt.Fprintf(&b, "COPY . /src/sdk/%s/\n", rssdk.Dir)
				fmt.Fprintf(&b, "RUN --mount=type=cache,id=w17-i18n-extract-cargo,target=/usr/local/cargo/registry"+
					" --mount=type=cache,id=w17-i18n-extract-target,target=/target,sharing=locked"+
					" find /src/sdk/%s -type f -exec touch {} + &&"+
					" CARGO_TARGET_DIR=/target CARGO_PROFILE_RELEASE_OPT_LEVEL=0"+
					" cargo install --locked --path /src/sdk/%s --features %s --bin %s --root /usr/local\n",
					rssdk.Dir, rssdk.Dir, rustExtractFeature, rustExtractBin)
			} else {
				// A release is a tag; a pseudo-version names a commit.
				ref, how := rssdk.Ref(version), "--rev"
				if rssdk.IsTag(ref) {
					how = "--tag"
				}
				fmt.Fprintf(&b, "RUN cargo install --locked --git %s %s %s --features %s --bin %s --root /usr/local %s\n",
					rssdk.Repo, how, ref, rustExtractFeature, rustExtractBin, rssdk.Crate)
			}
			fmt.Fprintf(&b, `ENTRYPOINT ["/usr/local/bin/%s"]`+"\n", rustExtractBin)
			return b.String()
		},
	},
}

// The Rust SDK's extractor: a binary of the runtime crate behind a feature, so
// a business tier that depends on the crate does not compile the parser.
const (
	rustExtractBin     = "w17-business-extract"
	rustExtractFeature = "extract"
)

// extractRunner builds (once per SDK version) and runs an extractor image.
// It is an interface so the tests can stand in for Docker.
type extractRunner interface {
	// run extracts the sentences of dir (project-root-relative) and returns
	// the catalog the extractor printed and its warnings.
	run(ctx context.Context, lang extractLanguage, version, codevContext, root, dir string) (catalog, warnings []byte, err error)
}

// readBusinessMsgids returns a sentences-only projection per non-Go business
// tier, and what the extractors warned about. A tier whose extractor cannot
// run is a warning naming why: its sentences then stay out of the catalogs,
// which the developer is told rather than finding out from a caller.
func readBusinessMsgids(ctx context.Context, runner extractRunner, root, genDir, sdkVersion, w17Path string, bundles []*codegenpb.LockBusinessBundle) ([]*codegenpb.ProtoFile, []string) {
	var out []*codegenpb.ProtoFile
	var warnings []string
	for _, b := range bundles {
		lang, ok := extractLanguages[b.GetLanguage()]
		if !ok {
			continue // Go ("" or "go") goes through its projection
		}
		dir := strings.Trim(path.Clean(filepath.ToSlash(b.GetRegister())), "/")
		if dir == "" || dir == "." || strings.HasPrefix(dir, "..") {
			continue // codegen refuses the register with its own message
		}
		codev := ""
		if w17Path != "" {
			codev = filepath.Join(root, filepath.FromSlash(w17Path), filepath.FromSlash(lang.sdkDir))
		} else if sdkVersion == "" {
			continue // codegen refuses the missing sdk_version with its own message
		}
		catalog, warn, err := runner.run(ctx, lang, sdkVersion, codev, root, dir)
		for _, l := range strings.Split(strings.TrimSpace(string(warn)), "\n") {
			if l = strings.TrimSpace(l); l != "" {
				warnings = append(warnings, l)
			}
		}
		if err != nil {
			warnings = append(warnings, fmt.Sprintf(
				"%s: the %s business tier's sentences were not read, so they are missing from the translation catalogs: %v",
				dir, lang.name, err))
			continue
		}
		var c i18nextract.Catalog
		if err := json.Unmarshal(catalog, &c); err != nil || c.Format != i18nextract.Format {
			warnings = append(warnings, fmt.Sprintf(
				"%s: the %s extractor printed no %s catalog (%v), so the tier's sentences are missing from the translation catalogs",
				dir, lang.name, i18nextract.Format, errOrFormat(err, c.Format)))
			continue
		}
		msgids := make([]string, 0, len(c.Messages))
		for _, m := range c.Messages {
			msgids = append(msgids, m.Msgid)
		}
		p := path.Join(strings.Trim(filepath.ToSlash(genDir), "/"), "domains", b.GetDomain(), "w17msgids", lang.name+".go")
		if f, ok := goprojection.Msgids(p, "w17msgids", msgids); ok {
			out = append(out, &codegenpb.ProtoFile{Filename: f.Path, Contents: f.Contents})
		}
	}
	sort.Strings(warnings)
	return out, warnings
}

func errOrFormat(err error, format string) any {
	if err != nil {
		return err
	}
	return fmt.Sprintf("format %q", format)
}

// extractRunnerFn is the runner codegen uses; the tests replace it.
var extractRunnerFn extractRunner = dockerExtract{}

// dockerExtract is the extractRunner of a real run.
type dockerExtract struct{}

// extractTimeout bounds one extractor's build and run. A first build fetches
// and compiles an SDK; Rust's compiles a parser.
const extractTimeout = 15 * time.Minute

var tagUnsafe = regexp.MustCompile(`[^a-zA-Z0-9_.-]`)

func (dockerExtract) run(ctx context.Context, lang extractLanguage, version, codev, root, dir string) ([]byte, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, extractTimeout)
	defer cancel()
	if _, err := exec.LookPath("docker"); err != nil {
		return nil, nil, fmt.Errorf("docker is not on PATH (the extractor runs in a container)")
	}
	abs, err := filepath.Abs(filepath.Join(root, filepath.FromSlash(dir)))
	if err != nil {
		return nil, nil, err
	}
	if _, err := os.Stat(abs); err != nil {
		return nil, nil, err
	}
	image := "w17-i18n-extract-" + lang.name + ":" + tagUnsafe.ReplaceAllString(version, "_")
	if codev != "" {
		image = "w17-i18n-extract-" + lang.name + ":codev"
	}
	// A released SDK's image is built once and kept; a checkout's is rebuilt
	// every run (Docker's layer cache makes an unchanged one quick).
	if codev != "" || exec.CommandContext(ctx, "docker", "image", "inspect", image).Run() != nil {
		buildCtx := "-"
		args := []string{"build", "-q", "-t", image}
		if codev != "" {
			buildCtx = codev
			args = append(args, "-f", "-")
		}
		args = append(args, buildCtx)
		cmd := exec.CommandContext(ctx, "docker", args...)
		cmd.Stdin = strings.NewReader(lang.dockerfile(version, codev != ""))
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return nil, nil, fmt.Errorf("build %s: %w: %s", image, err, lastLines(stderr.String(), 5))
		}
	}
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--network", "none",
		"-v", abs+":/project/"+dir+":ro", "-w", "/project", image, "--root", "/project", dir)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, nil, fmt.Errorf("run %s: %w: %s", image, err, lastLines(stderr.String(), 5))
	}
	return stdout.Bytes(), stderr.Bytes(), nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}
