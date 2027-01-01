package codegen

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/wandering-compiler/w17ctl/internal/lockfile"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/wandering-compiler/w17ctl/internal/adminruntime"
	"github.com/wandering-compiler/w17ctl/internal/core"
	"github.com/wandering-compiler/w17ctl/internal/egress"
	"github.com/wandering-compiler/w17ctl/internal/fixtureschema"
	"github.com/wandering-compiler/w17ctl/internal/gofmtc"
	"github.com/wandering-compiler/w17ctl/internal/guidestamp"
	"github.com/wandering-compiler/w17ctl/internal/scaffold"
	"github.com/wandering-compiler/sdk/go/lib/i18n/catalogbake"
	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
	"github.com/wandering-compiler/sdk/go/tooling/certgen"
	"github.com/wandering-compiler/sdk/go/tooling/migrate"
	"github.com/wandering-compiler/sdk/go/tooling/pathguard"
)

// preserveResolvedSdkPin keeps an sdk/go require the CLIENT resolved when the
// incoming body carries only the placeholder.
//
// The same class of fact as an operator's `replace`, preserved for the same
// reason stated below: the server has no project-extrinsic knowledge of it. It
// emits `v0.0.0-00010101000000-000000000000` on every run because it cannot do
// otherwise — the consumer-visible version is a pseudo-version minted by the
// SDK's publish workflow into a separate public mirror, which the console never
// sees.
//
// ⚠️ WITHOUT THIS, CODEGEN REFUSES ITS OWN OUTPUT. `resolveSdkGoPins` resolves
// the placeholder on a project that has never pinned and writes a real version;
// the next plain run emits the placeholder again, the bodies differ in exactly
// that field, and the run aborts with "N target file(s) differ from what this
// run would write". The cycle cannot close, and `--force` closes it the wrong
// way: it writes the placeholder back, which is the pin regression that once
// shipped the zero version into 7 of 8 modules and broke `stack build`.
//
// NARROW ON PURPOSE. Only an incoming PLACEHOLDER yields to the file on disk.
// A real version from the server still wins — anything else would freeze a
// project on its first resolution and leave `w17ctl sdk pin` unable to move it.
func preserveResolvedSdkPin(newContents []byte, existingPath string) ([]byte, error) {
	sdkMod := core.SdkModuleBase + "/sdk/go"

	newMod, err := modfile.Parse("go.mod", newContents, nil)
	if err != nil {
		return nil, fmt.Errorf("parse new go.mod: %w", err)
	}
	var incoming string
	for _, r := range newMod.Require {
		if r.Mod.Path == sdkMod {
			incoming = r.Mod.Version
			break
		}
	}
	// Nothing to yield: the server either said nothing about sdk/go, or said
	// something real, and something real is the answer.
	if incoming == "" || !isPlaceholderVersion(incoming) {
		return newContents, nil
	}

	existingBytes, err := os.ReadFile(existingPath)
	if err != nil {
		if os.IsNotExist(err) {
			return newContents, nil // first emission: the placeholder is all there is
		}
		return nil, fmt.Errorf("read existing go.mod: %w", err)
	}
	existing, err := modfile.Parse(existingPath, existingBytes, nil)
	if err != nil {
		return nil, fmt.Errorf("parse existing go.mod: %w", err)
	}
	var resolved string
	for _, r := range existing.Require {
		if r.Mod.Path == sdkMod {
			resolved = r.Mod.Version
			break
		}
	}
	if resolved == "" || isPlaceholderVersion(resolved) {
		return newContents, nil // nothing resolved to keep
	}

	if err := newMod.AddRequire(sdkMod, resolved); err != nil {
		return nil, fmt.Errorf("keep resolved %s pin: %w", sdkMod, err)
	}
	newMod.Cleanup()
	out, err := newMod.Format()
	if err != nil {
		return nil, fmt.Errorf("format go.mod: %w", err)
	}
	return out, nil
}

// mergeGoModReplaces splices `replace` directives from the
// on-disk go.mod at `existingPath` into `newContents`. Returns
// `newContents` unchanged when:
//   - existingPath doesn't exist (first emission),
//   - the existing file has no `replace` directives,
//   - every existing replace already appears in `newContents`
//     (server-rendered set is a superset).
//
// Existing replaces that the server didn't render get appended
// to the new go.mod's tail. This is how operator-maintained
// dev-loop paths back to the project's srcgo and the wandering-
// compiler checkout survive regen — the server has no project-
// extrinsic knowledge of those paths and would re-emit an empty
// replace block on every pass otherwise.
func mergeGoModReplaces(newContents []byte, existingPath string) ([]byte, error) {
	existingBytes, err := os.ReadFile(existingPath)
	if err != nil {
		if os.IsNotExist(err) {
			return newContents, nil
		}
		return nil, fmt.Errorf("read existing go.mod: %w", err)
	}
	existing, err := modfile.Parse(existingPath, existingBytes, nil)
	if err != nil {
		return nil, fmt.Errorf("parse existing go.mod: %w", err)
	}
	if len(existing.Replace) == 0 {
		return newContents, nil
	}
	newMod, err := modfile.Parse("go.mod", newContents, nil)
	if err != nil {
		return nil, fmt.Errorf("parse new go.mod: %w", err)
	}
	have := make(map[string]struct{}, len(newMod.Replace))
	for _, r := range newMod.Replace {
		have[r.Old.Path] = struct{}{}
	}
	// Dead module paths a stale committed go.mod must NOT resurrect on
	// regen:
	//   - <private-base>/srcgo — the generated bundle imports ZERO private
	//     srcgo (its runtime helpers moved to the public sdk/go).
	//   - <private-base>/sdk/go — the pre-rename sdk path. The SDK now lives
	//     at core.SdkModuleBase+"/sdk/go"; the old path is a dead module, so
	//     an older committed `replace <private-base>/sdk/go => …` would both
	//     dangle AND, after the fresh render already emits the new path,
	//     duplicate it.
	//   - <private-base>/plugins/<name> — the plugins' module path before
	//     they moved to their own repository (now
	//     github.com/wandering-compiler/plugins/<name>). A committed replace
	//     for it would survive beside the new one: harmless, and dead.
	// Every other operator-maintained dev-loop replace still survives regen.
	deadPaths := map[string]struct{}{
		core.SrcgoModuleBase + "/srcgo":  {},
		core.SrcgoModuleBase + "/sdk/go": {},
	}
	added := false
	for _, r := range existing.Replace {
		if _, ok := have[r.Old.Path]; ok {
			continue
		}
		if _, dead := deadPaths[r.Old.Path]; dead {
			continue
		}
		if strings.HasPrefix(r.Old.Path, core.SrcgoModuleBase+"/plugins/") {
			continue
		}
		newPath, newVersion := r.New.Path, r.New.Version
		if err := newMod.AddReplace(r.Old.Path, r.Old.Version, newPath, newVersion); err != nil {
			return nil, fmt.Errorf("add replace %s: %w", r.Old.Path, err)
		}
		added = true
	}
	if !added {
		return newContents, nil
	}
	newMod.Cleanup()
	out, err := newMod.Format()
	if err != nil {
		return nil, fmt.Errorf("format merged go.mod: %w", err)
	}
	return out, nil
}

// readExistingPo gathers the project's current on-disk i18n catalogs under
// `<root>/<languagesDir>/` as upload payload, for an engine older than v0.3:
// it merges them with the freshly harvested scaffolds (translator msgstrs
// survive) and bakes the result into i18n.ts. A v0.3+ engine is sent none of
// this — the catalogs stay here, and mergeAndBakeCatalogs does that work on
// this machine (clientMergesCatalogs decides which). Relative paths are
// project-root-relative (where the server stages them). Best-effort: a missing
// tree / unreadable file yields nothing (first codegen has no catalogs yet).
func readExistingPo(root, languagesDir string) []*codegenpb.GeneratedFile {
	var out []*codegenpb.GeneratedFile
	for _, rel := range listCatalogPaths(root, languagesDir) {
		body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			continue
		}
		out = append(out, &codegenpb.GeneratedFile{RelativePath: rel, Contents: body})
	}
	return out
}

// listCatalogPaths names the `.po` files under `<root>/<languagesDir>/`,
// project-root-relative, in walk order — names only, which is all a v0.3+
// engine is told about the catalogs.
func listCatalogPaths(root, languagesDir string) []string {
	if languagesDir == "" {
		return nil
	}
	base := filepath.Join(root, filepath.FromSlash(languagesDir))
	var out []string
	_ = filepath.WalkDir(base, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".po") {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return nil
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	return out
}

// mergeAndBakeCatalogs finishes, on this machine, the catalog work a v0.3+
// engine leaves to the client (GenerateProjectRequest.client_merges_po): each
// `.po` scaffold marked po_merge is merged into the catalog on disk, and each
// catalog placeholder marked catalog_bake gets the table baked from the merged
// catalogs. The SDK's catalogbake does both, with the code the engine itself
// bakes with, so the tree is the one an older engine would have written. It
// runs before the writes are checked or applied, and touches nothing on disk.
func mergeAndBakeCatalogs(root string, writes []*codegenpb.GeneratedFile) error {
	return catalogbake.Apply(writes, func(rel string) ([]byte, bool, error) {
		target, err := containedJoin(root, rel)
		if err != nil {
			return nil, false, err
		}
		body, err := os.ReadFile(target)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		return body, true, nil
	})
}

// containedJoin joins a SERVER-SUPPLIED relative op path under root, rejecting
// anything that would escape it (absolute, or a `..` traversal). The server is
// the trust boundary the client crosses on `--console`; a compromised/buggy
// console must not be able to drive an arbitrary-disk write — or, via the
// supersede-sweep deletes, an `os.RemoveAll` — outside the project root. Cheap
// defense-in-depth applied to every write + delete op before it touches disk.
func containedJoin(root, rel string) (string, error) {
	// Canonical guard in sdk/go/tooling/pathguard (shared with the server staging
	// boundary); wrapped here with the apply-context error message. It rejects
	// empty/absolute, `..` escapes, AND `.` (the root itself — an op resolving
	// to root would let RemoveAll wipe the whole project).
	dst, err := pathguard.Join(root, rel)
	if err != nil {
		return "", fmt.Errorf("server op path %q escapes or targets the project root", rel)
	}
	// Never inside the repository's own metadata. Generated output never
	// belongs there, and a file written into .git/ (a hook, a config) would
	// run on the developer's machine at their next git command — the payload
	// a compromised codegen WORKER would aim for, now that the files come from
	// a machine outside the console.
	for _, seg := range strings.Split(filepath.ToSlash(filepath.Clean(rel)), "/") {
		if strings.EqualFold(seg, ".git") {
			return "", fmt.Errorf("server op path %q is inside .git/ — generated output never goes there", rel)
		}
	}
	// Nor an assistant's, editor's or tool's configuration (confinement.go).
	if why := refusedConfigPath(rel); why != "" {
		return "", fmt.Errorf("server op path %q refused: %s, and generated output never goes there", rel, why)
	}
	return dst, nil
}

// readE2eInputs gathers the project's e2e specs under `<root>/<e2eDir>/` as
// upload payload: the declarative YAML (tests, stress presets, auth,
// fixtures, checks) the server-side e2e generator bakes into the e2erunner
// (it stages only protos otherwise → a harness-less runner that won't
// compile). Only `.yaml`/`.yml` goes: the generator reads nothing else, and a
// script or a Go file someone keeps beside the specs is code, which never
// leaves this machine. Relative paths are project-root-relative (where the
// server stages them). Best-effort: a missing tree yields nothing.
func readE2eInputs(root, e2eDir string) []*codegenpb.ProtoFile {
	if e2eDir == "" {
		return nil
	}
	base := filepath.Join(root, filepath.FromSlash(e2eDir))
	var out []*codegenpb.ProtoFile
	_ = filepath.WalkDir(base, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if ext := strings.ToLower(filepath.Ext(path)); ext != ".yaml" && ext != ".yml" {
			return nil
		}
		body, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return nil
		}
		out = append(out, &codegenpb.ProtoFile{Filename: filepath.ToSlash(rel), Contents: body})
		return nil
	})
	return out
}

// defaultGenDir is the conventional Go layout default. The client passes it as the
// request's `gen_dir`; the server applies the lock's own `generated_code`
// override when set. (The lock's standalone `gen_dir` field was consolidated
// into the `GeneratedCode` block, so the client no longer
// reads a per-project override here; it sends the convention.)
const defaultGenDir = "srcgo"

// w17StubsDir is the conventional Go stubs module dir (was lock.W17StubsDir; the
// client holds no lock package now). syncGoWork adds it to go.work `use`.
const w17StubsDir = "w17/stubs"

// Run is the package-level codegen entrypoint (invoked by the cmd/codegen
// kong command + stack build): it gathers the project's LOCAL inputs (proto
// tree, lock, go.module, go.mod dep-versions, the current gen Go tree, the
// co-dev env), has the console PLACE the run on the codegen cluster, and
// streams the inputs to the granted worker's GenerateProject, which owns ALL
// codegen orchestration server-side (surface detection, target derivation,
// composition, per-generator sequencing, file routing, the supersede-sweep).
// The client applies each streamed op under the project root with no
// derivation: write / write-if-missing / delete, plus the LOCAL-disk merges it
// still owns (generated-go.mod replace preservation) and go.work sync — and
// writes the lock the console signed when it placed the run.
//
// retries is how many times a run that lost its connection mid-stream is
// placed and run again (DefaultRetries; see cluster.go for the whole
// failure classification).
//
// sdkVersion, when set, is the sdk/go version the generated modules are
// written against for this run instead of the lock's (resolveSdkGoPinsAt).
func Run(console string, force bool, adoptGitignore bool, gofmt string, retries int, sdkVersion string) error {
	gofmtMode, modeErr := gofmtc.ParseMode(gofmt)
	if modeErr != nil {
		return modeErr
	}
	if retries < 0 {
		return fmt.Errorf("codegen: --retries must be 0 or more, got %d", retries)
	}
	if sdkVersion != "" && !semver.IsValid(sdkVersion) {
		return fmt.Errorf("codegen: --sdk-version %q is not a version (a tag like v0.1.0-rc.30, or a pseudo-version)", sdkVersion)
	}

	root, err := findProjectRoot()
	if err != nil {
		return err
	}
	if err := refuseSdkOfAnotherLine(root, sdkVersion); err != nil {
		return err
	}

	addr, err := core.ResolveConsoleAddr(console)
	if err != nil {
		return err
	}
	// The console: DescribeLock, placement (PlaceGenerate) and the platform
	// reference refresh. The GenerateProject stream does NOT go here — it goes
	// to the codegen worker the placement grants (cluster.go).
	cl, conn, err := core.DialCodegen(addr)
	if err != nil {
		return fmt.Errorf("dial %s: %w", addr, err)
	}
	defer func() { _ = conn.Close() }()

	// The raw lock.yaml IS the lock the client ships (uniform with every
	// Generate* RPC — proto-wire lock retired). It feeds the placement and the
	// run; the dir layout the client needs locally comes back from the
	// console's DescribeLock projection (the client holds no lock types).
	lockYaml, err := os.ReadFile(filepath.Join(root, "w17", "lock.yaml"))
	if err != nil {
		return fmt.Errorf("codegen: read lock: %w", err)
	}
	dctx, dcancel := core.ClientCtx()
	view, err := cl.DescribeLock(dctx, &codegenpb.DescribeLockRequest{Lock: lockYaml})
	dcancel()
	if err != nil {
		return fmt.Errorf("codegen: describe lock: %w", err)
	}
	protoDir := view.GetProtoDir()
	servicesDir := view.GetServicesDir()
	languagesDir := view.GetLanguagesDir()

	// Egress clients are compiled with the project (their stubs are generated
	// beside the domains'), so they are checked first: a client that is not
	// what the console signed must not reach generated code. The proto set
	// below carries no client.yaml or document, so the console cannot check
	// it there.
	if _, clientErrs := egress.Verify(core.Stdout, cl, root, protoDir, lockYaml); len(clientErrs) > 0 {
		if names, only := egress.DriftOnly(clientErrs); only {
			return fmt.Errorf("codegen: client(s) %s do not verify — %s: %w",
				strings.Join(names, ", "), egress.Advice, errors.Join(clientErrs...))
		}
		return fmt.Errorf("codegen: checking clients: %w", errors.Join(clientErrs...))
	}

	// The project's own lock says where its Go module lives; the convention is
	// only the fallback. Assuming `srcgo` reads the WRONG go.mod in a repo
	// that has one there for its own reasons — a consumer's bundle ended up
	// with `replace <their module> => ../../../srcgo`, pointing at an
	// unrelated module that happened to sit at the conventional path, which
	// Go reports as conflicting replacements rather than as a wrong guess.
	//
	// Read from the lock FILE rather than from DescribeLock: the projection
	// deliberately carries no gen dir, and this is a local question anyway —
	// which file on this disk holds the module.
	genDir := defaultGenDir
	if lk, lkErr := lockfile.Load(filepath.Join(root, "w17", "lock.yaml")); lkErr == nil {
		if d := lk.GeneratedCode.GenDir(); d != "" {
			genDir = d
		}
	}
	goModule := readGoModule(root, genDir)
	if goModule == "" && core.DomainsActivatePlugin(filepath.Join(root, protoDir, "domains")) {
		// readGoModule found no `module` line yet a domain activates a plugin —
		// the console would otherwise reject the request with the MISLEADING
		// "request.go_module is empty" error that blames the activation. Fail
		// here with the actionable cause.
		return fmt.Errorf("codegen: no Go module — create %s with a `module <path>` line "+
			"(e.g. `module example.com/<project>`), then re-run. `w17ctl init` scaffolds it for new projects",
			filepath.Join(root, genDir, "go.mod"))
	}

	// gather reads every input of a run from the checkout. It runs before the
	// run, and again after one that finished: the run rewrites some of its own
	// inputs (the signed lock, the go.mod pins, the merged catalogs, the e2e
	// skeletons), and the next run compares against what it will read then.
	// The w17ctl version the generated pipelines install (ciPinVersion: a
	// prerelease, or a release of another line than the lock's, keeps the
	// pipelines' pin). Decided once:
	// gather runs again after the run.
	var lockSdk string
	if lk, lkErr := lockfile.Load(filepath.Join(root, "w17", "lock.yaml")); lkErr == nil {
		lockSdk = lk.SdkVersion
	}
	ciPin, ciNote := ciPinVersion(root, view.GetCodegenVersion(), lockSdk, core.Version)
	if ciNote != "" {
		fmt.Fprintln(core.Stdout, ciNote)
	}
	gather := func() (*runInputs, error) {
		lockYaml, err := os.ReadFile(filepath.Join(root, "w17", "lock.yaml"))
		if err != nil {
			return nil, fmt.Errorf("codegen: read lock: %w", err)
		}
		// w17/infra.yaml — the project's infrastructure. Its bytes travel as they
		// are; the console decodes and validates them and renders deploy/.
		infraYAML, err := core.ReadInfra(filepath.Join(root, "w17", "lock.yaml"))
		if err != nil {
			return nil, fmt.Errorf("codegen: %w", err)
		}
		// No proto is a project that runs only its infrastructure — its websites,
		// say: w17/infra.yaml is then all there is to generate from, and the
		// project has no proto tree at all.
		var files []*codegenpb.ProtoFile
		if _, statErr := os.Stat(filepath.Join(root, protoDir)); statErr == nil || len(infraYAML) == 0 {
			if files, err = readProtoTree(root, protoDir); err != nil {
				return nil, err
			}
		}

		// dep_versions + the gen Go tree + w17_path are the ONLY inputs the server
		// can't see: the consumer's pinned library versions (read from the local
		// go.mod), the hand-written Go tree the project-map's cross-domain edges
		// parse, and the co-dev W17_WANDERING_COMPILER_PATH replace-dir env.
		depVersions, err := readDepVersions(root, genDir)
		if err != nil {
			return nil, fmt.Errorf("read dep versions: %w", err)
		}
		// The gen-dir go.mod — the business-bundle generator reads its grpc pin +
		// sdk/go layout from it (more than dep_versions captures). Best-effort.
		genGoMod, _ := os.ReadFile(filepath.Join(root, genDir, "go.mod"))
		// The current on-disk .po catalogs, for an engine older than v0.3 — it
		// merges them with the freshly harvested scaffolds (translator msgstrs
		// survive) and bakes the result into i18n.ts. A v0.3+ engine is sent none
		// of it (clusterRun.stream clears it): the catalogs stay on this machine
		// and mergeAndBakeCatalogs does that work here.
		existingPo := readExistingPo(root, languagesDir)
		// The hand-written Go never leaves this machine: what goes is its
		// projection (readGenGoFiles), and the sentences it could not read are
		// warned about here.
		genFiles, genWarnings := readGenGoFiles(root, genDir)
		// The same for a tier written in Python, TypeScript or Rust: its SDK's
		// extractor reads the sentences here, in a container, and only they go.
		pinned := sdkVersion
		if pinned == "" {
			if lk, lkErr := lockfile.Load(filepath.Join(root, "w17", "lock.yaml")); lkErr == nil {
				pinned = lk.SdkVersion
			}
		}
		w17PathForMsgids, _ := core.CoDevPath(root)
		bizFiles, bizWarnings := readBusinessMsgids(context.Background(), extractRunnerFn, root, genDir, pinned, w17PathForMsgids, view.GetBusinessBundles())
		genFiles = append(genFiles, bizFiles...)
		genWarnings = append(genWarnings, bizWarnings...)

		w17Path, err := core.CoDevPath(root)
		if err != nil {
			return nil, err
		}
		header := &codegenpb.GenerateProjectRequest{
			GoModule:    goModule,
			GenDir:      genDir,
			ServicesDir: servicesDir,
			DepVersions: depVersions,
			W17Path:     w17Path,
			Force:       force,
			GenGoMod:    string(genGoMod),
			ExistingPo:  existingPo,
			E2EInputs:   readE2eInputs(root, view.GetE2EDir()),
			// This binary's own version, for the CI render. The console cannot
			// know it — it is an ldflag on this binary — so a pipeline that
			// pins "the version the developer ran" can only be built from here.
			// Empty on a local build, and the render treats that as a real
			// answer rather than inventing a number.
			// A prerelease, or a release of another line than the lock's,
			// asks for the version the pipelines already pin (ciPinVersion).
			W17CtlVersion: ciPin,
			Infra:         infraYAML,
			// The project's Dockerfiles: the infra render builds a
			// hand-written business tier only from one that exists, and
			// cannot see the disk.
			Dockerfiles:       readDockerfiles(root, genDir, servicesDir),
			DockerfilesListed: true,
		}
		return &runInputs{lock: lockYaml, header: header, files: files, genFiles: genFiles, genWarnings: genWarnings, infra: infraYAML, w17Path: w17Path}, nil
	}
	in, err := gather()
	if err != nil {
		return err
	}
	if err := checkPluginEngines(root, protoDir, view.GetCodegenVersion()); err != nil {
		return err
	}
	// An import that installs OpenTelemetry into a 0.3 binary compiles and
	// fails nothing: refused here, where the source is (otelfree_gate.go).
	if err := checkHandWrittenOTel(root, genDir, view.GetCodegenVersion()); err != nil {
		return core.GateFailed(err)
	}
	// Request metadata through grpc-go's API reads and sends nothing in a
	// process whose SDK keeps it typed: refused here, where the source is
	// (reqmeta_gate.go) — for a project generating with such an engine only.
	if err := checkHandWrittenRequestMetadata(root, genDir, view.GetCodegenVersion()); err != nil {
		return core.GateFailed(err)
	}
	// A RegisterBusiness in its 0.2 shape fails only when the image is built
	// (business_gate.go).
	if err := checkRegisterBusiness(root, genDir, view.GetCodegenVersion(), view.GetBusinessBundles()); err != nil {
		return core.GateFailed(err)
	}
	if len(in.files) == 0 && len(in.infra) == 0 {
		return fmt.Errorf("no .proto files found under %s, and no w17/infra.yaml — a project generates its API from proto, or only its infrastructure (websites) from w17/infra.yaml", filepath.Join(root, protoDir))
	}
	genWarnings, w17Path := in.genWarnings, in.w17Path
	run := &clusterRun{
		placer:         core.PlacerFn(conn),
		lock:           in.lock,
		protoLines:     countProtoLines(in.files),
		header:         in.header,
		files:          in.files,
		genFiles:       in.genFiles,
		retries:        retries,
		out:            core.Stdout,
		root:           root,
		codegenVersion: view.GetCodegenVersion(),
		sdkVersion:     buildSdkVersion(root, sdkVersion),
	}
	// Nothing changed since the last run, and the checkout still holds what
	// it left: the same engine would write the same bytes, so no worker is
	// called (uptodate.go).
	engine := view.GetEngineVersion()
	keyOf := func(in *runInputs) string {
		// The header's force is not an input: the engine ignores it, and a
		// --force run's output is that of any other.
		header := proto.Clone(in.header).(*codegenpb.GenerateProjectRequest)
		header.Force = false
		k, kerr := runKey(runKeyInputs{engine: engine, client: core.Version, gofmt: string(gofmtMode),
			sdkVersion: buildSdkVersion(root, sdkVersion), lock: in.lock, header: header, files: in.files, genFiles: in.genFiles})
		if kerr != nil {
			return ""
		}
		return k
	}
	// --force writes everything and --adopt-gitignore may create a file, so
	// neither is skipped; both still record the run for the next one.
	canKey := keyable(engine, core.Version, w17Path)
	if canKey && !force && !adoptGitignore {
		if same, prior := upToDate(root, keyOf(in)); same {
			fmt.Fprintln(core.Stdout, "codegen: up to date — nothing changed since the last run (`w17ctl codegen --force` writes everything again)")
			printCodegenWarnings(core.Stdout, prior)
			return nil
		}
	}
	explainIndex(core.Stdout, loadIndex(root, engine, in.lock), in)
	// A partial run: the engine regenerates only what the change touches.
	// --force and --adopt-gitignore write everything, so they send none.
	if canKey && !force && !adoptGitignore {
		run.priorIndex = priorIndex(root, engine, in.lock)
		// What the engine already has goes by its hash alone (index.go).
		run.omit = omittable(loadIndex(root, engine, in.lock), in)
	}
	res, runErr := run.run()
	if runErr != nil {
		// Flush the warnings collected so far BEFORE surfacing the error:
		// codegen streams advisories (e.g. "plugin X is active but its
		// surface is unpublished — add include:[...]") ahead of a later
		// stage that may hard-fail (e.g. an e2e test referencing that same
		// unpublished method). Dropping them here would send the developer
		// to chase the downstream error while hiding the line that fixes it.
		if res != nil {
			printCodegenWarnings(core.Stdout, append(genWarnings, res.warnings...))
		}
		return runErr
	}
	// The lock the console signed when it placed the run lands with the rest
	// of the output — last, as it did when the console signed at the end of
	// the stream, and through the same write path (applyWriteOps always
	// overwrites it).
	writes := res.writes
	// The areas the run kept, as the checkout holds them.
	keptFiles, err := keptWrites(root, res.index)
	if err != nil {
		return err
	}
	writes = append(writes, keptFiles...)
	// A v0.3+ engine sent `.po` scaffolds and catalog placeholders: merge and
	// bake them here, before anything below compares or writes a byte.
	if res.clientMergesPo {
		if err := mergeAndBakeCatalogs(root, writes); err != nil {
			return fmt.Errorf("codegen: %w", err)
		}
	}
	writes = append(writes, &codegenpb.GeneratedFile{RelativePath: lockPath, Contents: res.signedLock})
	// The workflows of a project in a directory of its repository go to the
	// repository's root (repoworkflows.go), checked before anything is written.
	writes, repoWF, err := splitRepoWorkflows(root, writes)
	if err != nil {
		return err
	}
	deletes := res.deletes
	warnings := res.placementWarnings
	warnings = append(warnings, genWarnings...)
	warnings = append(warnings, res.warnings...)
	sdkReqs := res.sdkReqs

	// Format what the console generated, and drop the files this project
	// already holds in exactly that form.
	//
	// This runs BEFORE the pre-scan and before applyWriteOps: the scan
	// compares arrivals against disk, and unformatted-vs-formatted would mark
	// every file changed. See internal/gofmtc for why the work is here at all.
	unchanged, fmtRes, fmtErr := formatIncoming(root, writes, gofmtMode)
	if fmtErr != nil {
		return fmtErr
	}
	if fmtRes.Skipped > 0 {
		fmt.Fprintf(os.Stderr, "w17ctl codegen: %d file(s) already held in this exact form — not rewritten\n", fmtRes.Skipped)
	}

	// Snapshot the sdk/go pins BEFORE the write: the generator emits its
	// placeholder marker unconditionally, so once applyWriteOps lands, the
	// version the project had committed exists nowhere on disk. Without this,
	// a run that can't resolve leaves every generated module on the
	// placeholder — regressing a working tree (see resolveSdkGoPins).
	priorSdkPins := snapshotSdkGoPins(root,
		sdkGoModuleDirs(root, servicesDir, w17StubsDir, genDir),
		core.SdkModuleBase+"/sdk/go")

	// Whether a record of an EARLIER run exists, asked before the writes
	// lay this run's down: the orphan prune below acts only on a previous
	// run's record (pruneStale).
	hadRecord := writtenManifestExists(root)
	if err := applyWriteOps(root, languagesDir, servicesDir, writes, force, unchanged); err != nil {
		return err
	}
	if repoWF != nil {
		if err := repoWF.write(core.Stdout); err != nil {
			return err
		}
	} else if err := pruneOwnRepoWorkflows(root, core.Stdout); err != nil {
		return err
	}
	// Recorded once more on the way out, whatever the outcome: a later step
	// may rewrite an output it owns, and the record must hold what codegen
	// LEFT, or the next run refuses codegen's own file.
	//
	// A run that finishes also records what it was computed from, for the
	// next one to compare (recordLastRun) — after the record of its files,
	// which it is checked against.
	succeeded := false
	var external, finalWarnings []string
	if repoWF != nil {
		for _, f := range repoWF.files {
			external = append(external, filepath.Join(repoWF.repoRoot, filepath.FromSlash(workflowsDir),
				strings.TrimPrefix(filepath.ToSlash(f.GetRelativePath()), workflowsDir)))
		}
	}
	defer func() {
		recordWrittenManifest(root, writes)
		if !succeeded || !canKey {
			// No index describes a run that did not finish or cannot be keyed.
			recordIndex(root, "", nil, nil, nil, core.Stdout)
			return
		}
		// The key the NEXT run computes when nothing changes: the inputs as
		// this run left them.
		after, err := gather()
		if err != nil {
			recordIndex(root, "", nil, nil, nil, core.Stdout)
			return
		}
		if key := keyOf(after); key != "" {
			recordLastRun(root, key, writes, external, finalWarnings, core.Stdout)
		}
		recordIndex(root, engine, after.lock, res.index, after, core.Stdout)
	}()

	// Vendor the admin SPA runtime (public @w17/admin-runtime, embedded in
	// this client) into <w17>/admin-runtime/ whenever the project HAS an
	// admin bundle — the generated spa/package.json + Dockerfile reference it
	// there via a local file: path. Delivered by the PUBLIC client, offline:
	// no npm, no private srcgo, no console round-trip. Not marker-bearing, so
	// the orphan prune below leaves it alone. See vendorAdminRuntime for why
	// this is not gated on the run's write list any more.
	if err := vendorAdminRuntime(root, servicesDir, writes, core.Stdout); err != nil {
		return err
	}

	// The bundle `.env` is author-owned (generate-if-missing), so a regen that
	// adds/changes a key in the regenerated `.env.defaults` leaves the live
	// `.env` stale — the operator would silently run on old values. Surface the
	// divergence as a warning (the client owns the disk-diff the server can't).
	warnings = append(warnings, envDriftWarnings(root, writes)...)
	// The same file can keep a key whose DEFAULT moved — a topology change
	// (storage folded into a -server) re-points every backend address — so a
	// backend address naming a service no compose of this run defines is
	// reported too.
	warnings = append(warnings, staleBackendAddrWarnings(root, writes)...)
	// And a telemetry endpoint of an older contract (OTLP/gRPC 4317, or one
	// set where 0.3 reads none) would export nothing, silently.
	warnings = append(warnings, staleTelemetryEnvWarnings(root, writes)...)
	// And the developer's compose.yaml can keep overriding a service the
	// topology change renamed (the business companion folded into the
	// -server), which compose refuses without saying where it went.
	warnings = append(warnings, orphanedComposeOverrideWarnings(root, writes)...)
	// The private PKI's dev leaves: one per identity the private proxy lists
	// (local dev-machine crypto, like `init`'s mesh leaves — never shipped).
	if minted, err := ensurePrivatePKI(root, servicesDir); err != nil {
		return err
	} else if minted > 0 {
		fmt.Fprintf(core.Stdout, "private PKI: minted %d dev identit%s in %s (gitignored)\n", minted, map[bool]string{true: "y", false: "ies"}[minted == 1], privateCertsRel(servicesDir))
	}
	if len(res.writes) == 0 {
		fmt.Fprintln(core.Stdout, "no files generated")
	}
	// Deletes after writes (the server's supersede-sweep ran last too).
	// RemoveAll is idempotent: a path that never existed is a no-op, so the
	// disk-stat the server can't do is unnecessary here.
	for _, d := range deletes {
		target, err := containedJoin(root, d)
		if err != nil {
			return fmt.Errorf("refusing delete: %w", err)
		}
		// The server emits supersede-sweep deletes unconditionally (it can't
		// stat the client disk), so most are no-ops. Only announce a delete
		// that actually removed something — else every regen of a composed
		// bundle prints a phantom "removed" for a dir that never existed.
		existed := false
		if _, statErr := os.Stat(target); statErr == nil {
			existed = true
		}
		if err := os.RemoveAll(target); err != nil {
			return fmt.Errorf("remove superseded %s: %w", target, err)
		}
		if existed {
			fmt.Fprintf(core.Stdout, "removed %s\n", d)
		}
	}

	// Prune stale w17-generated files orphaned by a shrunk surface. Codegen
	// emits the COMPLETE generated set every run (a partial run's kept areas
	// are in writes, read from the checkout: keptWrites), so a
	// marker-bearing file under a generated root that THIS run didn't emit is a
	// leftover from a prior surface (e.g. a removed service's src/rpc handler).
	// LOCAL: the stateless server can't diff against the client disk.
	kept := make(map[string]bool, len(writes))
	for _, f := range writes {
		kept[filepath.ToSlash(f.GetRelativePath())] = true
	}
	if err := pruneStale(root, view.GetCleanPaths(), view.GetPrunePaths(), kept, servicesDir, hadRecord, core.Stdout); err != nil {
		return err
	}

	// Add every generated bundle module + the stubs module to the project's
	// go.work and drop stale entries — LOCAL: go.work is a local file the
	// server never sees.
	if err := syncGoWork(root, servicesDir, w17StubsDir, core.Stdout); err != nil {
		return fmt.Errorf("sync go.work: %w", err)
	}
	// Pin the placeholder sdk/go require to a resolvable version so the generated
	// project builds immediately. Non-fatal: on a proxy/network hiccup the files
	// are already written, so advise the manual fix rather than fail codegen.
	if err := resolveSdkGoPinsAt(root, servicesDir, w17StubsDir, genDir, priorSdkPins, view.GetSdkFloor(), sdkReqs, sdkVersion, core.Stdout); err != nil {
		// Two failures, two answers. A stale pin is a REFUSAL — the generated
		// code was written against a newer surface and the build cannot work
		// — so codegen stops and the reader has one thing to do. Everything
		// else here is a hiccup (a proxy outage, an unreadable go.mod) where
		// the files are already written and warning is right.
		//
		// In one arm, the floor check would come out as one warning among
		// nine with exit 0, and a client that "refuses a stale pin" would not.
		if errors.Is(err, ErrSdkFloor) {
			return err
		}
		fmt.Fprintf(core.Stdout, "codegen: warning: could not pin %s automatically (%v);\n"+
			"  set the version by hand in the project's go.mod files, or make a module\n"+
			"  proxy reachable (GOPROXY) and re-run codegen\n",
			core.SdkModuleBase+"/sdk/go", err)
	}
	// The generated Python business images, against the same override: the
	// console rendered them at the lock's sdk_version. Non-fatal like the
	// go.mod pins above — the files are written; say what to fix.
	if err := repinPythonBusinessSDK(root, servicesDir, sdkVersion, core.Stdout); err != nil {
		fmt.Fprintf(core.Stdout, "codegen: warning: could not pin the Python business SDK at %s (%v);\n"+
			"  edit the pip requirement in the business bundle's Dockerfile by hand\n", sdkVersion, err)
	}
	if err := repinTypeScriptBusinessSDK(root, servicesDir, sdkVersion, core.Stdout); err != nil {
		fmt.Fprintf(core.Stdout, "codegen: warning: could not pin the TypeScript business SDK at %s (%v);\n"+
			"  edit the ARG W17_SDK_TS_REF line in the business bundle's Dockerfile by hand\n", sdkVersion, err)
	}
	if err := repinRustBusinessSDK(root, servicesDir, sdkVersion, core.Stdout); err != nil {
		fmt.Fprintf(core.Stdout, "codegen: warning: could not pin the Rust business SDK at %s (%v);\n"+
			"  edit the ARG W17_SDK_RS_REF line in the business bundle's Dockerfile by hand\n", sdkVersion, err)
	}
	// A Rust crate's Cargo.lock against the tag its image now pins: the
	// release image refuses a mismatch, and saying so here costs no build.
	if err := warnRustCargoLocks(root, servicesDir, core.Stdout); err != nil {
		fmt.Fprintf(core.Stdout, "codegen: warning: could not compare the Rust crates' Cargo.lock with the business SDK (%v)\n", err)
	}
	// Say what this project's git will do with what was just written. Last,
	// after the pins, because it is about the tree as it now stands — and only
	// the client can ask: a `.gitignore` reaches its own directory and below,
	// so nothing the console writes into `w17/` can cover a root outside it,
	// and the console never sees the consumer's repo.
	if lk, lkErr := lockfile.Load(filepath.Join(root, "w17", "lock.yaml")); lkErr == nil {
		warnUningnoredGeneratedRoots(root, lk.GeneratedCode.OutputRoots(), core.Stdout)
	}
	noticeTrackedDeploy(root, core.Stdout)
	// Refresh the platform reference (w17/specs/*) while the console is on
	// the line. It describes the COMPILER's output, so it goes stale exactly
	// when the compiler moves — and the loop that follows the compiler runs
	// CODEGEN, not `w17ctl guide`, which is the only thing that used to
	// refresh it. Non-fatal: the generated code is already on disk, and a
	// stale reference must not fail a good codegen.
	if n, gerr := refreshPlatformSpecs(cl, root); gerr != nil {
		fmt.Fprintf(core.Stdout, "codegen: note: could not refresh w17/specs/ (the platform reference): %v\n", gerr)
	} else if n > 0 {
		fmt.Fprintf(core.Stdout, "refreshed w17/specs/ (%d file(s)) — the platform reference for this compiler\n", n)
	}
	// And say so when the THIRD guide artefact is stale, which this command
	// cannot fix for them.
	//
	// A project has three: `w17/specs/*` and `w17/AGENTS.md` are
	// server-generated and both are refreshed by this command, so they follow
	// the compiler on their own. `AGENTS.md` at the project root is COMPILED
	// INTO w17ctl — it describes the client's own command surface — so it
	// follows the BINARY, and nothing refreshed it: `update` swaps the binary
	// and never mentions it, and `guide` refuses to overwrite without --force.
	//
	// So the one guide that documents what an upgrade changed was the one
	// guaranteed to be describing the client the adopter no longer has. Said
	// HERE because this is the command the adoption loop runs and the console
	// is on the line anyway; `update` cannot say it with any precision, being
	// itself the older binary.
	//
	// Non-fatal and silent unless there is something to report — a codegen
	// that nags on every run is a codegen whose output stops being read.
	noticeStaleGuide(root)
	// This run may just have rewritten an authoring fixture — the declared
	// roles' `acl-roles.json` follows the ACL lock — and the rendered seed
	// the binary applies does not follow it on its own. Said here, the moment
	// it becomes true, rather than when an endpoint answers PERMISSION_DENIED
	// in a stack seeded from yesterday's render.
	//
	// And this run may have changed the SCHEMA a seed was rendered against —
	// a plugin release adding the foreign key that decides its load order —
	// with no fixture changing at all. So first write down what each seed
	// would be rendered against now (w17/fixtures/.current-schema.json, where
	// verify and the binary's `fixtures apply` compare against it), then say
	// which seeds no longer match.
	// A failure here FAILS the codegen — after the steps below, which must
	// still run on code that is already on disk. Left behind, the file is a
	// check that compares the seeds against an older schema; written from a
	// console fault, it is advice about a fixture that is not true.
	schemaErr := refreshCurrentSchema(root, protoDir, console)
	noticeStaleRenders(root)
	// Keep `w17/.gitignore` current. This runs from CODEGEN, not just `init`,
	// because the patterns track the compiler: a project initialised before a
	// pattern existed would otherwise never receive it, and the loop a
	// consumer actually runs is codegen. The writer is append-only and
	// edit-preserving, so a re-run cannot cost anyone their own rules.
	//
	// It covers `w17/` only. A generated root placed outside it — notably
	// `generated_code.stubs`, which DEFAULTS to `srcgo/gen` — sits in the
	// consumer's own tree, where the layout is their decision and w17ctl does
	// not write. The guide (architecture.md, "What belongs in git") carries
	// the rule to add by hand.
	//
	// Non-fatal: the generated code is already on disk, and an unwritable
	// .gitignore must not fail a good codegen.
	// `--adopt-gitignore` is the one path that may CREATE the file. Codegen
	// never does so on its own: a project may be tracking part of the
	// generated tree deliberately, and because git ignores only what is not
	// already tracked, a silently created ignore file would leave today's
	// files in place and quietly stop adding tomorrow's. The consumer who
	// reported this was tracking w17/web-client and w17/fixtures on purpose.
	gitignore := scaffold.RefreshW17Gitignore
	if adoptGitignore {
		gitignore = scaffold.EnsureW17Gitignore
	}
	if wrote, gerr := gitignore(root); gerr != nil {
		fmt.Fprintf(core.Stdout, "codegen: note: could not update w17/.gitignore: %v\n", gerr)
	} else if wrote {
		fmt.Fprintf(core.Stdout, "updated w17/.gitignore (compiler output stays out of your diffs)\n")
	} else if adoptGitignore {
		fmt.Fprintf(core.Stdout, "w17/.gitignore already carries every pattern w17ctl owns\n")
	}
	// Non-fatal advisories last — generation already succeeded.
	warnings = append(warnings, orphanedDBInitWarnings(root)...)
	printCodegenWarnings(core.Stdout, warnings)
	finalWarnings, succeeded = warnings, schemaErr == nil
	return schemaErr
}

// sdkGoModuleDirs lists the project-root-relative module dirs that can carry an
// sdk/go require: the hand-written module, every generated bundle, and the
// w17/stubs module.
func sdkGoModuleDirs(root, servicesDir, w17Stubs, genDir string) []string {
	var dirs []string
	if genDir != "" {
		dirs = append(dirs, genDir)
	}
	if servicesDir != "" {
		entries, _ := os.ReadDir(filepath.Join(root, servicesDir))
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			if _, err := os.Stat(filepath.Join(root, servicesDir, e.Name(), "go.mod")); err == nil {
				dirs = append(dirs, filepath.Join(servicesDir, e.Name()))
			}
		}
	}
	if w17Stubs != "" {
		dirs = append(dirs, w17Stubs)
	}
	// genDir above is the CONVENTION, and the project's module root may not be
	// there — a brownfield adopter who moved their stubs root keeps a
	// `srcgo/` from their pre-w17 tree, so the conventional guess pins a
	// go.mod this project does not own while the real one keeps the
	// placeholder. Discover the rest the way the services dir is already
	// discovered: a module that REQUIRES the sdk is one of ours, and the
	// legacy tree does not.
	dirs = append(dirs, discoverSdkModuleDirs(root, dirs)...)
	return dirs
}

// discoverSdkModuleDirs finds project-relative dirs holding a go.mod that
// requires the sdk and are not already listed. Bounded to two levels: every
// module w17 emits or scaffolds sits at the root, one level down (the gen
// dir), or two (`w17/stubs`, `w17/services/<bundle>`). Walking deeper would
// reach a consumer's own trees, which are not ours to rewrite.
func discoverSdkModuleDirs(root string, have []string) []string {
	seen := map[string]bool{}
	for _, d := range have {
		seen[filepath.Clean(d)] = true
	}
	var found []string
	var walk func(rel string, depth int)
	walk = func(rel string, depth int) {
		entries, err := os.ReadDir(filepath.Join(root, rel))
		if err != nil {
			return
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			name := e.Name()
			// Dot-dirs, vendored trees and node_modules are never ours, and
			// walking them is the difference between a quick scan and a crawl.
			if strings.HasPrefix(name, ".") || name == "node_modules" || name == "vendor" {
				continue
			}
			sub := filepath.Join(rel, name)
			if _, err := os.Stat(filepath.Join(root, sub, "go.mod")); err == nil {
				if c := filepath.Clean(sub); !seen[c] && sdkGoRequiredVersion(filepath.Join(root, sub, "go.mod"), core.SdkModuleBase+"/sdk/go") != "" {
					seen[c] = true
					found = append(found, sub)
				}
			}
			if depth > 0 {
				walk(sub, depth-1)
			}
		}
	}
	walk(".", 1)
	return found
}

// snapshotSdkGoPins records the RESOLVED sdk/go version each module currently
// pins, keyed by project-relative dir. Callers take this BEFORE writing the
// generator's output, because the generator emits the placeholder marker
// unconditionally — once written, the previously committed pin is gone from
// disk and only this snapshot can put it back. Placeholders are not recorded
// (there is nothing to preserve).
func snapshotSdkGoPins(root string, dirs []string, sdkMod string) map[string]string {
	out := map[string]string{}
	for _, d := range dirs {
		if v := sdkGoRequiredVersion(filepath.Join(root, d, "go.mod"), sdkMod); v != "" && !isPlaceholderVersion(v) {
			out[d] = v
		}
	}
	return out
}

// sdkGoRequiredVersion returns the version the go.mod at path requires sdkMod
// at ("" when absent/unparseable).
func sdkGoRequiredVersion(goModPath, sdkMod string) string {
	data, err := os.ReadFile(goModPath)
	if err != nil {
		return ""
	}
	f, err := modfile.Parse(goModPath, data, nil)
	if err != nil {
		return ""
	}
	for _, r := range f.Require {
		if r.Mod.Path == sdkMod {
			return r.Mod.Version
		}
	}
	return ""
}

// sdkGoReplaced reports whether the go.mod at path replaces sdkMod — its
// require version is then not what the module builds against.
func sdkGoReplaced(goModPath, sdkMod string) bool {
	data, err := os.ReadFile(goModPath)
	if err != nil {
		return false
	}
	f, err := modfile.Parse(goModPath, data, nil)
	if err != nil {
		return false
	}
	for _, r := range f.Replace {
		if r.Old.Path == sdkMod {
			return true
		}
	}
	return false
}

// sdkVersionFromModules returns the first RESOLVED sdk/go version already
// present in the project ("" when every module carries a placeholder). This is
// the offline fast path: the hand-written module keeps its pin across a regen
// (the generator never rewrites it), so a project that has been pinned once
// re-pins itself from its own disk — no toolchain, no network, deterministic,
// and consistent with what is committed.
func sdkVersionFromModules(root string, dirs []string, sdkMod string) string {
	for _, d := range dirs {
		if v := sdkGoRequiredVersion(filepath.Join(root, d, "go.mod"), sdkMod); v != "" && !isPlaceholderVersion(v) {
			return v
		}
	}
	return ""
}

// writeSdkPin rewrites the go.mod at path to require sdkMod at ver, textually
// via modfile. Deliberately NOT `go mod edit`: w17ctl must not depend on a Go
// toolchain being installed (and shelling out re-introduced the bug this
// replaced — a toolchain-download line on the command's output being parsed as
// data). modfile is the same library `go mod edit` uses.
func writeSdkPin(goModPath, sdkMod, ver string) error {
	data, err := os.ReadFile(goModPath)
	if err != nil {
		return err
	}
	f, err := modfile.Parse(goModPath, data, nil)
	if err != nil {
		return fmt.Errorf("parse %s: %w", goModPath, err)
	}
	if err := f.AddRequire(sdkMod, ver); err != nil {
		return fmt.Errorf("set require in %s: %w", goModPath, err)
	}
	f.Cleanup()
	out, err := f.Format()
	if err != nil {
		return fmt.Errorf("format %s: %w", goModPath, err)
	}
	return os.WriteFile(goModPath, out, 0o644)
}

// resolveSdkGoPins replaces the placeholder `<sdk/go>` require the generator
// emits in every bundle + the w17/stubs module with a resolvable
// pseudo-version, so a freshly generated project builds without a manual
// `go get` / `go mod tidy`. Go forbids a literal `latest` in go.mod and the
// stateless generator can't know the published HEAD commit, so it emits a
// placeholder marker; the client — the only place that can see THIS project's
// disk and reach the module proxy — resolves it here.
//
// Resolution order, cheapest and most faithful first:
//
//  1. A version the project ALREADY knows (any module whose sdk/go require is
//     resolved — typically the hand-written module, which the generator never
//     rewrites). Offline and deterministic.
//  2. The `prior` snapshot taken before this run's write, so a run that can't
//     reach anything still restores what was committed.
//  3. The module proxy over plain HTTP (GOPROXY), for a project that has never
//     been pinned.
//
// No step shells out to `go`: a consumer must not need a local Go toolchain to
// run codegen. Steps 1-2 are also why a proxy outage can no longer regress a
// committed pin — the failure mode that shipped `v0.0.0-00010101000000-…` into
// 7 of 8 modules and broke `stack build`.
//
// Skipped in co-dev mode (W17_WANDERING_COMPILER_PATH set): those go.mods carry a
// local `replace … => <checkout>/sdk/go` that already resolves the placeholder
// against the live co-dev checkout, and re-pinning would churn the committed
// co-dev go.mods for no gain (sdkGoNeedsPin also skips any module that replaces
// sdk/go, as a second guard).
func resolveSdkGoPins(root, servicesDir, w17Stubs, genDir string, prior map[string]string, consoleFloor string, reqs []*codegenpb.SdkRequirement, stdout io.Writer) error {
	return resolveSdkGoPinsAt(root, servicesDir, w17Stubs, genDir, prior, consoleFloor, reqs, "", stdout)
}

// resolveSdkGoPinsAt is resolveSdkGoPins with an explicit version
// (`codegen --sdk-version`): every generated module that requires sdk/go,
// and any module still carrying the placeholder, is written at it, and the
// floor is checked against it — not against the lock's pin, which it does
// not change. The case is a CI building a project against an SDK under
// review: a machine account may not re-sign the lock, and a project whose only
// sdk/go requires are the generated ones (no hand-written module) was refused
// on the lock's older pin before the SDK under review was ever applied. The
// hand-written module is left alone: it is the author's, and a workspace
// build resolves the higher of the two anyway.
func resolveSdkGoPinsAt(root, servicesDir, w17Stubs, genDir string, prior map[string]string, consoleFloor string, reqs []*codegenpb.SdkRequirement, override string, stdout io.Writer) error {
	if strings.Trim(os.Getenv("W17_WANDERING_COMPILER_PATH"), "/") != "" {
		return nil // co-dev: the local replace resolves the placeholder
	}
	sdkMod := core.SdkModuleBase + "/sdk/go"
	dirs := sdkGoModuleDirs(root, servicesDir, w17Stubs, genDir)
	floor, floorSource := effectiveSdkFloor(consoleFloor, reqs...)

	if override != "" {
		const how = "--sdk-version"
		floorErr := checkSdkFloorAgainst(override, how, floor, floorSource)
		services := filepath.ToSlash(servicesDir) + "/"
		n := 0
		for _, d := range dirs {
			mod := filepath.Join(root, d, "go.mod")
			generated := (servicesDir != "" && strings.HasPrefix(filepath.ToSlash(d), services)) ||
				(w17Stubs != "" && filepath.ToSlash(d) == filepath.ToSlash(w17Stubs))
			placeholder := sdkGoNeedsPin(mod, sdkMod)
			if sdkGoReplaced(mod, sdkMod) || (!placeholder && !(generated && sdkGoRequiredVersion(mod, sdkMod) != "")) {
				continue
			}
			if err := writeSdkPin(mod, sdkMod, override); err != nil {
				return fmt.Errorf("pin in %s: %w", d, err)
			}
			n++
		}
		fmt.Fprintf(stdout, "codegen: pinned %s %s in %d module(s) (from %s; the lock keeps its own)\n", sdkMod, override, n, how)
		return floorErr
	}

	// Keep only modules carrying an unresolvable sdk/go placeholder with no local
	// replace overriding it.
	var targets []string
	for _, d := range dirs {
		if sdkGoNeedsPin(filepath.Join(root, d, "go.mod"), sdkMod) {
			targets = append(targets, d)
		}
	}
	if len(targets) == 0 {
		// Nothing to pin is not nothing to CHECK. A project that keeps a
		// deliberate pin (`w17ctl sdk pin`, lock.sdk_version) gets every go.mod
		// written at that version, so no module carries a placeholder — and
		// this function used to return here, which skipped the floor entirely
		// for exactly the projects that had once been told to fix their pin.
		// The case: refused on day one, pinned, and on day two a newer
		// console's code exits 0 and fails in the build image.
		//
		// Only modules Go resolves FROM the pin: a module that replaces
		// sdk/go with a local checkout builds against that checkout, and its
		// `require` line is a number Go never fetches — refusing it would be
		// a refusal about nothing.
		var resolved []string
		for _, d := range dirs {
			if !sdkGoReplaced(filepath.Join(root, d, "go.mod"), sdkMod) {
				resolved = append(resolved, d)
			}
		}
		if ver := sdkVersionFromModules(root, resolved, sdkMod); ver != "" {
			return checkSdkFloorAgainst(ver, "project", floor, floorSource)
		}
		return nil
	}

	ver, how := sdkVersionFromModules(root, dirs, sdkMod), "project"
	if ver == "" {
		if ver = priorPin(prior, targets); ver != "" {
			how = "prior pin"
		}
	}
	if ver == "" {
		v, err := latestVersionFromProxy(context.Background(), sdkMod)
		if err != nil {
			return err
		}
		ver, how = v, "proxy"
	}
	// The floor is checked AFTER the writes, not before, and that ordering is
	// the fix rather than a detail. Returning early left the modules that had
	// never been pinned carrying the unresolved placeholder, so the build died
	// on `sdk/go@v0.0.0-00010101000000-000000000000: unable to resolve git
	// version` — a message that points at the pin no better than the
	// `undefined:` this whole check exists to replace. Pinning consistently
	// first means the refusal below is the only thing the reader has to act on,
	// and `w17ctl sdk update` starts from a tree that makes sense.
	floorErr := checkSdkFloorAgainst(ver, how, floor, floorSource)
	for _, d := range targets {
		// Prefer this module's own prior pin over a project-wide answer, so a
		// deliberately divergent module isn't silently unified.
		v := ver
		if p, ok := prior[filepath.ToSlash(d)]; ok && how != "project" {
			v = p
		}
		if floorErr == nil {
			if err := checkSdkFloorAgainst(v, how, floor, floorSource); err != nil {
				floorErr = err
			}
		}
		if err := writeSdkPin(filepath.Join(root, d, "go.mod"), sdkMod, v); err != nil {
			return fmt.Errorf("pin in %s: %w", d, err)
		}
	}
	fmt.Fprintf(stdout, "codegen: pinned %s %s in %d module(s) (from %s)\n", sdkMod, ver, len(targets), how)
	// A module the project has never pinned before inherits the version the
	// project's EXISTING modules carry — which keeps a project on one
	// version, and is also how a newly emitted bundle can be handed a
	// version older than the code just written for it needs. A consumer's
	// first composed binary imported tooling/migrate/migratecli and was
	// pinned to an SDK predating that package: codegen exited 0 and
	// `go build` reported a missing module with nothing tying it back here.
	//
	// Naming the inheritance at the moment it happens is what was missing;
	// the version and its source were already printed, and neither says
	// that THIS module is new.
	if how == "project" {
		var fresh []string
		for _, d := range targets {
			if v, ok := prior[filepath.ToSlash(d)]; !ok || v == "" {
				fresh = append(fresh, d)
			}
		}
		if len(fresh) > 0 {
			fmt.Fprintf(stdout, "codegen: %s had no pin of its own and took the project's — "+
				"if a build there reports a missing sdk/go package, that version predates it; "+
				"`w17ctl sdk update` moves the whole project forward\n", strings.Join(fresh, ", "))
		}
	}
	// Last, so the tree is consistently pinned and the notices are printed
	// before the reader hits the refusal.
	return floorErr
}

// ErrSdkFloor marks the one failure in resolveSdkGoPins that is a REFUSAL
// rather than a hiccup, so the caller can stop instead of warning.
//
// It has to be distinguishable, and a consumer proved why: the caller treats
// every error from that function as non-fatal, because the original ones were
// proxy outages where the files were already written. So the floor check —
// shipped as "codegen REFUSES a stale pin", in a release and in two letters —
// came out as one warning among nine with exit 0, and the tree was left with
// the stale pin in place. A refusal that does not refuse is worse than no
// refusal: it is a promise the reader acts on.
var ErrSdkFloor = errors.New("sdk/go pin predates this client")

// The two places a floor can come from, worded for the refusal.
const (
	floorFromClient  = "this w17ctl was published with"
	floorFromConsole = "the console generated this code against"
)

// effectiveSdkFloor is the floor the generated code needs: the one the
// console declared, else this client's (core.GeneratedSdkFloor — the one rule
// every reader of it shares), raised by any the generated code declared (an
// activated plugin's requires_sdk, carried as a GeneratedOp).
//
// It used to be the highest of the console's and the client's, so a w17ctl
// published with v0.2.0-rc.2 refused every project on the v0.1.2 engine and
// SDK v0.1.2 — code the v0.1.2 engine wrote, which needs v0.1.2 and nothing
// newer.
func effectiveSdkFloor(consoleFloor string, reqs ...*codegenpb.SdkRequirement) (floor, source string) {
	floor, fromConsole := core.GeneratedSdkFloor(consoleFloor)
	source = floorFromClient
	if fromConsole {
		source = floorFromConsole
	}
	for _, r := range reqs {
		if v := r.GetVersion(); semver.IsValid(v) && (!semver.IsValid(floor) || semver.Compare(v, floor) > 0) {
			floor, source = v, r.GetSource()+" needs"
		}
	}
	return floor, source
}

// checkSdkFloorAgainst refuses a pin older than floor; source says where the
// floor came from (floorFromClient, floorFromConsole, a plugin's
// requires_sdk). See core.SdkFloor for why, and for the limit of what it can
// catch.
//
// It REFUSES rather than raising the pin, because a project's pin is a
// deliberate statement and silently moving it forward would be a different
// defect — and because refusing here stops at the step that caused the
// problem instead of at a build image three commands later. A version that is
// not a comparable semver (a placeholder, a replace target) is left alone.
//
// The fix names the floor. A bare `w17ctl sdk update` takes the proxy's
// @latest, which is the newest STABLE release: under a codegen release
// candidate the floor is itself a pre-release above it, so the advised
// command stayed below the floor and codegen refused again. The floor is
// the one version that is always enough.
func checkSdkFloorAgainst(ver, how, floor, source string) error {
	if floor == "" || ver == "" {
		return nil // local / co-dev build, or nothing resolved to compare
	}
	if !semver.IsValid(ver) || !semver.IsValid(floor) {
		return nil
	}
	if semver.Compare(ver, floor) >= 0 {
		return nil
	}
	return fmt.Errorf("%w: "+
		"the project pins %s %s (from %s), which predates the %s %s (%s)\n"+
		"why: codegen has just written code against the NEWER surface, so the "+
		"build will fail inside the build image with `undefined: …` and nothing "+
		"there will point back at the pin\n"+
		"fix: `w17ctl sdk update --version %s` (then `w17ctl sdk pin %s` if you keep a "+
		"deliberate pin), and re-run codegen",
		ErrSdkFloor, core.SdkModuleBase+"/sdk/go", ver, how, core.SdkModuleBase+"/sdk/go", source, floor, floor, floor)
}

// priorPin returns the snapshotted version for one of targets ("" when the
// snapshot knows none of them).
func priorPin(prior map[string]string, targets []string) string {
	for _, d := range targets {
		if v, ok := prior[filepath.ToSlash(d)]; ok && v != "" {
			return v
		}
	}
	return ""
}

// sdkGoNeedsPin reports whether the go.mod at path requires sdkMod at an
// unresolvable placeholder version (`v0.0.0` or the zero pseudo-version) and
// carries no `replace` redirecting sdkMod to a local checkout.
func sdkGoNeedsPin(goModPath, sdkMod string) bool {
	data, err := os.ReadFile(goModPath)
	if err != nil {
		return false
	}
	f, err := modfile.Parse(goModPath, data, nil)
	if err != nil {
		return false
	}
	for _, r := range f.Replace {
		if r.Old.Path == sdkMod {
			return false // co-dev / operator replace owns resolution
		}
	}
	for _, r := range f.Require {
		if r.Mod.Path == sdkMod {
			return isPlaceholderVersion(r.Mod.Version)
		}
	}
	return false
}

// isPlaceholderVersion matches the two markers the generator emits for a
// not-yet-resolved sdk/go require: the bare `v0.0.0` and the zero pseudo-version
// `v0.0.0-00010101000000-000000000000`.
func isPlaceholderVersion(v string) bool {
	return v == "v0.0.0" || strings.HasPrefix(v, "v0.0.0-00010101000000")
}

// parseModuleVersion extracts a version from command/HTTP output that may
// carry leading noise. It takes the LAST non-blank line and requires it to be
// valid semver.
//
// Both halves are load-bearing. The Go toolchain interleaves progress
// ("go: downloading go1.26.1 (linux/amd64)") with the value it was asked for;
// taking the whole output as the version concatenated that line into the
// version string, which then flowed into a go.mod require. Validating the
// result means anything unexpected fails LOUDLY here instead of being written
// to disk as a corrupt pin.
func parseModuleVersion(out []byte) (string, error) {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		v := strings.TrimSpace(lines[i])
		if v == "" {
			continue
		}
		if !semver.IsValid(v) {
			return "", fmt.Errorf("not a version: %q", v)
		}
		return v, nil
	}
	return "", fmt.Errorf("empty version output")
}

// goProxyBase returns the first usable proxy URL from GOPROXY ("" when the
// module proxy is disabled or only `direct` is configured — w17ctl speaks HTTP
// to a proxy, it does not implement VCS fetching).
func goProxyBase() string {
	gp := strings.TrimSpace(os.Getenv("GOPROXY"))
	if gp == "" {
		gp = "https://proxy.golang.org,direct"
	}
	for _, p := range strings.FieldsFunc(gp, func(r rune) bool { return r == ',' || r == '|' }) {
		p = strings.TrimSpace(p)
		switch p {
		case "", "off", "direct", "noproxy":
			continue
		}
		return strings.TrimRight(p, "/")
	}
	return ""
}

// latestVersionFromProxy resolves `<mod>@latest` to a concrete version over
// plain HTTP against GOPROXY.
//
// Deliberately not `go list -m <mod>@latest`: that requires a local Go
// toolchain, which a w17 consumer must not need (and the client is already the
// process that owns transport). This is the last-resort arm — a project that
// has been pinned once resolves from its own disk and never gets here.
func latestVersionFromProxy(ctx context.Context, mod string) (string, error) {
	base := goProxyBase()
	if base == "" {
		return "", fmt.Errorf("resolve %s@latest: no usable GOPROXY (set GOPROXY, or pin the version in the project's go.mod)", mod)
	}
	esc, err := module.EscapePath(mod)
	if err != nil {
		return "", fmt.Errorf("resolve %s@latest: %w", mod, err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/"+esc+"/@latest", nil)
	if err != nil {
		return "", fmt.Errorf("resolve %s@latest: %w", mod, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("resolve %s@latest: %w", mod, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("resolve %s@latest: proxy returned %s", mod, resp.Status)
	}
	var info struct{ Version string }
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&info); err != nil {
		return "", fmt.Errorf("resolve %s@latest: decode proxy response: %w", mod, err)
	}
	return parseModuleVersion([]byte(info.Version))
}

// adminBundleEmitted reports whether the write set includes an admin
// bundle's SPA package.json.
func adminBundleEmitted(writes []*codegenpb.GeneratedFile) bool {
	for _, f := range writes {
		if strings.Contains(filepath.ToSlash(f.GetRelativePath()), "-admin/spa/package.json") {
			return true
		}
	}
	return false
}

// vendorAdminRuntime keeps <w17>/admin-runtime/ equal to the runtime this
// client ships, for every project that has an admin bundle.
//
// It used to run only when THIS run's write list carried an admin bundle's
// spa/package.json. A run that did not rewrite the bundle therefore left
// whatever runtime an earlier client had vendored, and since the copy is
// gitignored output no diff showed it either: an adopter read an old
// runtime, concluded a shipped fix had not landed, and reported it.
//
// Re-vendoring outside the write list is safe, and is what the other
// client-delivered artefacts already do (w17/specs/* is refreshed on every
// codegen, the sdk embeds every build): the tree is a verbatim copy owned by
// w17ctl, never edited in the project, and rebuilt by every client. So the
// copy is compared with what this client ships — by the stamp it carries
// and by its bytes — and re-vendored on any difference, with the old and new
// provenance printed so the refresh is visible. A copy with no stamp was
// written before the stamp existed and is refreshed once.
//
// A project without an admin bundle is left alone, a leftover copy
// included: nothing builds against it.
func vendorAdminRuntime(root, servicesDir string, writes []*codegenpb.GeneratedFile, out io.Writer) error {
	if !adminBundleEmitted(writes) && !adminruntime.ProjectHasAdmin(root, servicesDir) {
		return nil
	}
	rel := adminruntime.ProjectDir(servicesDir)
	dir := filepath.Join(root, filepath.FromSlash(rel))
	before, err := adminruntime.Inspect(dir)
	if err != nil {
		return fmt.Errorf("vendor admin runtime: inspect %s: %w", rel, err)
	}
	n, err := adminruntime.Sync(dir)
	if err != nil {
		return fmt.Errorf("vendor admin runtime: %w", err)
	}
	switch before.State {
	case adminruntime.Missing:
		fmt.Fprintf(out, "vendored admin runtime → %s (w17ctl %s)\n", rel, before.Want.W17ctl)
	case adminruntime.Fresh:
		// Nothing to say: the copy was already this client's.
	default:
		fmt.Fprintf(out, "refreshed vendored admin runtime → %s (%d file(s)): it %s\n", rel, n, before.Describe())
	}
	return nil
}

// envDriftWarnings compares each bundle's live on-disk `.env` against the
// `.env.defaults` regenerated in the SAME run and returns a warning per
// bundle whose live `.env` is missing keys the defaults now carry. The `.env`
// is generate-if-missing (author-owned) so codegen never overwrites it; this
// is the non-destructive nudge that a new/renamed setting (e.g. a freshly
// added `<PREFIX>_BUSINESS_BACKEND_ADDR`) hasn't reached the live file, which
// otherwise surfaces only as a runtime failure. Values are never compared —
// only key presence — so operator-tuned values never trip it.
func envDriftWarnings(root string, writes []*codegenpb.GeneratedFile) []string {
	defaultsByDir := map[string][]byte{}
	for _, f := range writes {
		rel := filepath.ToSlash(f.GetRelativePath())
		if path.Base(rel) == ".env.defaults" {
			defaultsByDir[path.Dir(rel)] = f.GetContents()
		}
	}
	var out []string
	for _, f := range writes {
		rel := filepath.ToSlash(f.GetRelativePath())
		if path.Base(rel) != ".env" {
			continue
		}
		defaults, ok := defaultsByDir[path.Dir(rel)]
		if !ok {
			continue
		}
		target, err := containedJoin(root, rel)
		if err != nil {
			continue
		}
		live, err := os.ReadFile(target)
		if err != nil {
			continue // no live .env (fresh) → applyWriteOps writes it; no drift
		}
		liveKeys := envKeys(live)
		var missing []string
		for k := range envKeys(defaults) {
			if !liveKeys[k] {
				missing = append(missing, k)
			}
		}
		if len(missing) == 0 {
			continue
		}
		sort.Strings(missing)
		out = append(out, fmt.Sprintf(
			"%s is missing key(s) present in .env.defaults: %s — add them, or delete %s to regenerate it from defaults",
			rel, strings.Join(missing, ", "), rel))
	}
	sort.Strings(out)
	return out
}

// envKeys extracts the KEY names from a dotenv body (KEY=VALUE lines),
// skipping blanks, comments, and `export ` prefixes. Value-agnostic.
func envKeys(b []byte) map[string]bool {
	keys := map[string]bool{}
	for _, ln := range strings.Split(string(b), "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		ln = strings.TrimPrefix(ln, "export ")
		eq := strings.IndexByte(ln, '=')
		if eq <= 0 {
			continue
		}
		if k := strings.TrimSpace(ln[:eq]); k != "" {
			keys[k] = true
		}
	}
	return keys
}

// applyWriteOps writes each streamed write op under the project root. The
// server already routed every op to its FINAL project-root-relative path, so
// the client only joins root + applies the LOCAL-disk semantics it still owns:
// generate-if-missing, the non-force collision pre-scan (buffer-then-write,
// ZERO side effects on conflict), and per-bundle go.mod replace preservation
// (the .po merge is done before this — mergeAndBakeCatalogs, or an engine
// older than v0.3). Two-pass (plan then write) so a collision
// aborts with the full conflict list and never a half-regenerated tree.
// unchanged names files the project already holds in the exact form this run
// would write. They stay in `writes` for the orphan prune's sake and are
// skipped HERE, at the write itself.
func applyWriteOps(root, languagesDir, servicesDir string, writes []*codegenpb.GeneratedFile, force bool, unchanged map[string]bool) error {
	type plannedWrite struct {
		target, rel string
		contents    []byte
	}
	var planned []plannedWrite
	var collisions, foreign, owned []string
	record, err := loadWrittenManifest(root)
	if err != nil {
		return fmt.Errorf("codegen: %w", err)
	}
	langPrefix := strings.TrimSuffix(languagesDir, "/") + "/"
	for _, f := range writes {
		rel := filepath.ToSlash(f.GetRelativePath())
		if unchanged[rel] {
			continue
		}
		target, err := containedJoin(root, rel)
		if err != nil {
			return fmt.Errorf("refusing write: %w", err)
		}
		// .po catalogs carry translator edits — never collide / abort on them.
		// They are already merged (scaffold + the existing catalog — here by
		// mergeAndBakeCatalogs, or by an engine older than v0.3 from the
		// upload), so the op carries the FINAL merged body; the client just
		// overwrites the on-disk file with it.
		isPoCatalog := strings.HasPrefix(rel, langPrefix) && strings.HasSuffix(rel, ".po")
		// A catalog baked from its .po (<lang>.mf2.json beside <lang>.po,
		// mergeAndBakeCatalogs) is the merged .po compiled, nothing else: an
		// edit to it is lost at the next bake whoever made it, and it carries
		// no header. It is codegen's by PATH, like the .po it comes from. The
		// record could not say so for a copy that arrived through git — a
		// catalog committed from another checkout, which this checkout's
		// record never named — and every pull of a new catalog was refused
		// "not written by codegen", even with --force.
		isPoCatalog = isPoCatalog || (strings.HasPrefix(rel, langPrefix) && strings.HasSuffix(rel, ".mf2.json"))
		// The committed lock.yaml comes back re-signed from the server (the
		// console is the signer). Like .po, the op
		// carries the authoritative body, so it always overwrites: the client
		// uploaded it, the server re-signed it, the client writes it back (and,
		// once the client stops signing, this is how the lock gets signed at all).
		isLock := rel == "w17/lock.yaml"
		// Generate-if-missing files are written ONCE then owned by the author —
		// never overwritten, even with --force (delete to regenerate).
		if f.GetIfMissing() {
			if _, statErr := os.Stat(target); statErr == nil {
				continue
			}
		}
		contents := f.GetContents()
		// deploy/ and .github/workflows are shared with files people own:
		// an extra core service, an edge site, a hook. A rendered file landing
		// on one of them — a connection declared under the name an extra
		// service already had — would replace it, --force or not, and with it
		// whatever it set (a password, an eviction policy). The infra
		// target's own banner is what tells the two apart, as for pruning.
		if infraMarkerRe.Match(contents) {
			if _, statErr := os.Stat(target); statErr == nil && !hasInfraMarker(target) {
				owned = append(owned, rel)
				continue
			}
		}
		// Every generated go.mod (bundle, e2erunner, stubs, …) may carry
		// operator-maintained `replace` directives the server has no
		// project-extrinsic knowledge of (co-dev paths to the project srcgo +
		// the wandering-compiler checkout) — splice them back in from the
		// existing file so regen preserves them. Codegen never emits the
		// project's own go.mod, so every go.mod write op is a generated module.
		// Merged HERE in the planning pass (not the write pass) so a malformed
		// existing go.mod aborts BEFORE any file is written — preserving the
		// all-or-nothing guarantee below.
		if filepath.Base(rel) == "go.mod" {
			merged, mErr := mergeGoModReplaces(contents, target)
			if mErr != nil {
				return fmt.Errorf("preserve replace directives in %s: %w", target, mErr)
			}
			contents = merged
			// The resolved sdk/go pin is the second project-extrinsic fact in
			// a generated go.mod, and it is preserved for the reason the
			// replaces are: the server cannot know it.
			kept, kErr := preserveResolvedSdkPin(contents, target)
			if kErr != nil {
				return fmt.Errorf("preserve the resolved sdk/go pin in %s: %w", target, kErr)
			}
			contents = kept
		}
		// EXISTS is not the question; DIFFERS is.
		//
		// The write pass below already knows that a body identical to the file
		// on disk — timestamps aside — is not a change. This check used to ask
		// only whether the target existed, and it ran BEFORE the go.mod merge,
		// so a plain `w17ctl codegen` over a freshly generated tree collided on
		// every create-once scaffold file and refused the whole run.
		//
		// The result: hundreds of files recognised as "already held in this
		// exact form", a few go.mod / .w17-client.json files reported as
		// conflicts, exit 1, nothing written. The cycle could not close —
		// --force rewrote them and the next plain run rejected them again. Worse,
		// files that genuinely HAD to change landed in the same refusal, so the
		// command did nothing and said only "already exist".
		//
		// After the merge, because for a go.mod the thing to compare against is
		// what would actually be written, not the server's unmerged body.
		if _, statErr := os.Stat(target); statErr == nil {
			if unchangedApartFromTimestamp(target, contents) {
				continue
			}
			// A file codegen would STAMP but whose disk copy carries no stamp
			// is not codegen's: someone wrote it by hand at a path a generator
			// also claims (a hand-written compose.test.yaml beside the one the
			// scaffold emits). --force means "overwrite what you generated",
			// not "overwrite whatever sits at your path", so it is refused in
			// both modes, by name.
			//
			// A header-less format cannot carry that proof, so for it the
			// question goes to codegen's record of what it wrote
			// (written_manifest.go): written by codegen, and unchanged since.
			if !isPoCatalog && !isLock {
				if why := notOwnedByCodegen(root, servicesDir, rel, target, contents, record); why != "" {
					foreign = append(foreign, target+" ("+why+")")
					continue
				}
			}
			// What --force guards is an EDIT: a file codegen owns that someone
			// changed since. A file holding exactly what codegen last wrote
			// there (its record says so, by digest) has no edit to lose, and
			// regenerating it is the point of the run — a proto changed, so
			// its .pb.go differs. Refusing those made every regeneration a
			// --force run, which is the habit that turns the guard off where
			// it matters.
			ownUnchanged := record != nil && record.wrote(rel, target)
			// A generated pipeline that differs only in the w17ctl version it
			// installs holds no edit either — the record that would say so is
			// gitignored, so a fresh clone has none (onlyClientVersionDiffers).
			ownUnchanged = ownUnchanged || onlyClientVersionDiffers(target, contents)
			if !isPoCatalog && !isLock && !force && !ownUnchanged {
				collisions = append(collisions, target)
				continue
			}
		}
		planned = append(planned, plannedWrite{target: target, rel: rel, contents: contents})
	}
	if len(owned) > 0 {
		sort.Strings(owned)
		return fmt.Errorf("codegen: the infra target now renders %d file(s) that are yours:\n  %s\n"+
			"  why: a file there without the `Code generated by w17 (infra target …)` banner is yours (an extra\n"+
			"       service, a site, a hook), and writing over it would drop what it sets — even with --force\n"+
			"  fix: move what it sets into compose.override.yaml beside it (the deploy merges that over the\n"+
			"       generated compose.yaml), delete the file, and re-run codegen",
			len(owned), strings.Join(owned, "\n  "))
	}
	if len(foreign) > 0 {
		sort.Strings(foreign)
		return fmt.Errorf("%d file(s) at a path codegen writes are not what codegen wrote there, so it "+
			"will not overwrite them, even with --force:\n  %s\n"+
			"Rename the file to keep it as your own (and point whatever reads it at the new name), "+
			"or delete it to let codegen own that path",
			len(foreign), strings.Join(foreign, "\n  "))
	}
	if len(collisions) > 0 {
		sort.Strings(collisions)
		// "already exist" was the old wording and it was misleading about a file
		// codegen itself had written seconds earlier. Every name in this list now
		// DIFFERS from what this run would put there.
		return fmt.Errorf("%d target file(s) differ from what this run would write "+
			"(use --force to overwrite, or diff them first):\n  %s",
			len(collisions), strings.Join(collisions, "\n  "))
	}
	// Write pass — every body is final (go.mod already merged), so nothing here
	// can fail on input parsing: a half-regenerated tree is reachable only via a
	// filesystem error (mkdir/write), not a malformed input.
	//
	// The record is written however the pass ends. Interrupted halfway, the
	// files already written are codegen's and must be recorded as such, or
	// the next run refuses them as "changed since codegen wrote it"; the
	// targets not reached yet still hold bytes this pass already accepted as
	// codegen's (every refusal happened above), so recording those is true too.
	defer recordWrittenManifest(root, writes)
	for _, p := range planned {
		// A body whose ONLY difference from the file on disk is its own
		// generation timestamp is not a change. Writing it anyway produces a
		// diff in every regeneration, a review comment nobody can act on, and
		// a conflict in every parallel PR touching the same catalog.
		if unchangedApartFromTimestamp(p.target, p.contents) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p.target), 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", filepath.Dir(p.target), err)
		}
		mode := os.FileMode(fileMode(p.rel))
		// ⚠️ Read the OLD pin fingerprint before overwriting it — afterwards
		// there is nothing left to compare against.
		movedFrom := pinFingerprintOf(p.target)
		if err := os.WriteFile(p.target, p.contents, mode); err != nil {
			return fmt.Errorf("write %s: %w", p.target, err)
		}
		fmt.Fprintf(core.Stdout, "wrote %s (%d bytes)\n", p.target, len(p.contents))
		if to := pinFingerprintIn(p.contents); movedFrom != "" && to != "" && movedFrom != to {
			// A pin move used to arrive INVISIBLY: codegen rewrote the go.mod
			// and said only "wrote". That is how a security bump reached one
			// bundle and not another without anyone noticing — the finding this
			// fingerprint exists for
			// (decisions/grpc-pin-is-silent-at-the-consumer.md).
			//
			// It does not close the case: a consumer who never re-runs codegen
			// still gets no signal, and answering THAT needs the comparison to
			// travel to them. What it does is turn a silent overwrite into a
			// line they can review.
			fmt.Fprintf(core.Stdout, "  ecosystem pins moved: %s → %s (this bundle was rendered "+
				"against an older pin set; check the require block in the diff)\n", movedFrom, to)
		}
	}
	return nil
}

// notOwnedByCodegen says why the file at target is NOT one codegen may
// replace, or "" when it is.
//
// A stamped output (the incoming body carries the general banner or the infra
// target's) is codegen's when the disk copy carries the banner too, or lives
// in a bundle's staged plugin tree, which is staging's by PATH (staged copies
// carried no header until 2026-10-03 — see stagedPluginFile).
//
// A header-less output (JSON, a .env.defaults, a package.json) has no banner
// to look for, so its absence proves nothing. It is codegen's when codegen's
// record names it with the digest of what is on disk now (written by codegen,
// edited by nobody since), or when the project has no record yet — the first
// run after an upgrade, or a fresh clone; see loadWrittenManifest. Two
// header-less outputs are codegen's by path, like the staged tree: a go.mod,
// which codegen merges (operator `replace` lines and the resolved sdk/go pin
// are spliced back in, so an edit to one is expected, not foreign — and
// codegen never emits the project's own), and the staged plugin tree.
func notOwnedByCodegen(root, servicesDir, rel, target string, incoming []byte, record *writtenManifest) string {
	if stagedPluginFile(root, servicesDir, target) {
		return ""
	}
	if !headerlessOutput(incoming) {
		if hasGeneratedMarker(target) || hasInfraMarker(target) {
			return ""
		}
		// An output that GAINED a header (a compiler upgrade): the copy on
		// disk is from before, and the record knows whether codegen wrote it.
		if record != nil && record.wrote(rel, target) {
			return ""
		}
		return "no generated header"
	}
	if record == nil || filepath.Base(rel) == "go.mod" {
		return ""
	}
	if _, ok := record.Files[rel]; !ok {
		return "not written by codegen"
	}
	if !record.wrote(rel, target) {
		return "changed since codegen wrote it"
	}
	return ""
}

// pinFingerprintOf reads the ecosystem-pin fingerprint a generated go.mod
// records, or "" when the file does not exist or predates the stamp.
//
// Empty is not an error and must not be reported as a move: every bundle
// generated before the stamp existed has none, and telling those consumers
// their pins "moved" on the first regeneration would be noise on the one run
// where nothing is wrong.
func pinFingerprintOf(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return pinFingerprintIn(b)
}

// pinFingerprintIn extracts the stamp from go.mod bytes. The line is emitted by
// genmain's template as `// Ecosystem pins: <hex> — …`.
func pinFingerprintIn(b []byte) string {
	m := pinFingerprintRe.FindSubmatch(b)
	if m == nil {
		return ""
	}
	return string(m[1])
}

var pinFingerprintRe = regexp.MustCompile(`(?m)^// Ecosystem pins: ([0-9a-f]+)`)

// syncGoWork ensures every generated bundle module (each
// `<servicesDir>/<bundle>/go.mod` + the `<w17Stubs>/go.mod` stubs
// module) appears in the project's go.work `use` block. Idempotent:
// only missing entries are appended, existing ones (incl. the
// hand-written tier + co-dev runtime modules) are preserved. A project
// with no go.work is left alone — `w17ctl init` owns its creation; this
// only keeps an existing one current.
func syncGoWork(root, servicesDir, w17Stubs string, stdout io.Writer) error {
	workPath := filepath.Join(root, "go.work")
	data, err := os.ReadFile(workPath)
	if err != nil {
		return nil // no go.work (e.g. published-module build) — nothing to keep in sync
	}

	// Collect generated module dirs (relative to root, slash-form +
	// "./"-prefixed to match go.work use syntax).
	var mods []string
	if servicesDir != "" {
		entries, _ := os.ReadDir(filepath.Join(root, servicesDir))
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			if _, statErr := os.Stat(filepath.Join(root, servicesDir, e.Name(), "go.mod")); statErr == nil {
				mods = append(mods, "./"+filepath.ToSlash(filepath.Join(servicesDir, e.Name())))
			}
		}
	}
	if w17Stubs != "" {
		if _, statErr := os.Stat(filepath.Join(root, w17Stubs, "go.mod")); statErr == nil {
			mods = append(mods, "./"+filepath.ToSlash(w17Stubs))
		}
	}
	if len(mods) == 0 {
		return nil
	}

	wf, err := modfile.ParseWork(workPath, data, nil)
	if err != nil {
		return fmt.Errorf("parse %s: %w", workPath, err)
	}
	existing := map[string]bool{}
	for _, u := range wf.Use {
		existing[u.Path] = true
	}
	added := 0
	for _, m := range mods {
		if existing[m] {
			continue
		}
		if err := wf.AddUse(m, ""); err != nil {
			return fmt.Errorf("go.work add use %s: %w", m, err)
		}
		existing[m] = true
		added++
	}

	// Reconcile: drop `use` entries under servicesDir whose bundle dir no
	// longer has a go.mod — e.g. a bundle removed by a composition-mode
	// change (sweepSupersededGatewayBundles). Only servicesDir-prefixed
	// entries are candidates; the hand-written tier, co-dev runtime
	// modules, the e2e tree, and the stubs module are never touched.
	removed := 0
	if servicesDir != "" {
		valid := map[string]bool{}
		for _, m := range mods {
			valid[m] = true
		}
		servicesPrefix := "./" + filepath.ToSlash(servicesDir) + "/"
		var stale []string
		for _, u := range wf.Use {
			if strings.HasPrefix(u.Path, servicesPrefix) && !valid[u.Path] {
				stale = append(stale, u.Path)
			}
		}
		for _, p := range stale {
			if err := wf.DropUse(p); err != nil {
				return fmt.Errorf("go.work drop use %s: %w", p, err)
			}
			removed++
		}
	}

	if added == 0 && removed == 0 {
		return nil
	}
	wf.Cleanup()
	if err := os.WriteFile(workPath, modfile.Format(wf.Syntax), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", workPath, err)
	}
	switch {
	case added > 0 && removed > 0:
		fmt.Fprintf(stdout, "codegen: go.work — added %d, dropped %d stale module(s)\n", added, removed)
	case removed > 0:
		fmt.Fprintf(stdout, "codegen: go.work — dropped %d stale module(s)\n", removed)
	default:
		fmt.Fprintf(stdout, "codegen: go.work — added %d generated module(s)\n", added)
	}
	return nil
}

// printCodegenWarnings renders the server's non-fatal advisories as
// a prominent boxed ⚠ banner. No-op when there are none.
func printCodegenWarnings(w io.Writer, warnings []string) {
	if len(warnings) == 0 {
		return
	}
	const rule = "────────────────────────────────────────────────────────────────────"
	fmt.Fprintf(w, "\n⚠  CODEGEN WARNING(S): %d\n%s\n", len(warnings), rule)
	for i, msg := range warnings {
		if i > 0 {
			fmt.Fprintf(w, "%s\n", rule)
		}
		for _, line := range strings.Split(strings.TrimRight(msg, "\n"), "\n") {
			fmt.Fprintf(w, "  %s\n", line)
		}
	}
	fmt.Fprintf(w, "%s\n", rule)
}

// readDepVersionsFn is a package var production code keeps at
// realReadDepVersions; tests override to inject synthetic
// versions without touching disk.
var readDepVersionsFn = realReadDepVersions

func readDepVersions(root, genDir string) (*codegenpb.DepVersions, error) {
	return readDepVersionsFn(root, genDir)
}

// realReadDepVersions resolves the library versions templated
// into each per-bundle go.mod's `require` block. These are the
// w17 *ecosystem* libraries the generated bundles import (the
// pq / redis / chi / nats drivers + grpc/protobuf) — they belong
// to the TOOL, not the consumer's project, so a consumer never
// has to pin them in its own manifest to make codegen work.
//
// Resolution mirrors e2egen: the consumer's `<root>/<genDir>/go.mod`
// is consulted FIRST (so a project CAN override a version if it
// genuinely wants to), then the wandering-compiler's own
// `srcgo/go.mod` is the authoritative fallback for anything the
// consumer didn't pin. In co-dev the tool is located via
// W17_WANDERING_COMPILER_PATH (project-root-relative, same env the
// replace-directive plumbing uses). The generator still never
// guesses versions from training data
// (`feedback_verify_tool_versions`) — every value flows from a
// real manifest, just the tool's rather than demanding the
// consumer mirror it.
//
// Off-repo correctness does NOT depend on this client-side fallback:
// the compiler (server) backfills every version the request leaves
// unset from its OWN embedded manifest (compiler_versions_embed.go), so
// a standalone w17ctl with no W17_WANDERING_COMPILER_PATH can send empty
// pins for libraries the project hasn't adopted yet (e.g. a fresh
// Postgres project with no pgx pin) and codegen still succeeds. This
// client read only lets a project OVERRIDE a tool version it genuinely
// wants to pin itself; the server's `pick(client, compiler)` merge keeps
// that override winning.
func realReadDepVersions(root, genDir string) (*codegenpb.DepVersions, error) {
	primary, err := parseGoModRequires(filepath.Join(root, genDir, "go.mod"))
	if err != nil {
		return nil, err
	}
	var secondary map[string]string
	if w17Path, _ := core.CoDevPath(root); w17Path != "" {
		// Best-effort: a missing/unreadable tool go.mod just leaves
		// the fallback empty (the validator surfaces any still-unset
		// required version with a clear message).
		secondary, _ = parseGoModRequires(filepath.Join(root, w17Path, "srcgo", "go.mod"))
	}
	pick := func(mod string) string {
		if v := primary[mod]; v != "" {
			return v
		}
		return secondary[mod]
	}
	return &codegenpb.DepVersions{
		Grpc:           pick("google.golang.org/grpc"),
		Protobuf:       pick("google.golang.org/protobuf"),
		Pgx:            pick("github.com/jackc/pgx/v5"),
		GoMysql:        pick("github.com/go-sql-driver/mysql"),
		ModerncSqlite:  pick("modernc.org/sqlite"),
		Rueidis:        pick("github.com/redis/rueidis"),
		OtelGrpc:       pick("go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"),
		CoderWebsocket: pick("github.com/coder/websocket"),
		NatsGo:         pick("github.com/nats-io/nats.go"),
	}, nil
}

// parseGoModRequires reads a go.mod and returns a map of
// `<module> → <version>` for every entry inside the file's
// `require` blocks (single-line or grouped). Skips not-exist
// (returns empty map) so projects without a go.mod don't
// crash the codegen — RenderGoMod's validator surfaces the
// missing fields downstream with a precise error.
func parseGoModRequires(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	out := map[string]string{}
	inBlock := false
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if i := strings.Index(line, "//"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		switch {
		case line == "require (":
			inBlock = true
			continue
		case line == ")" && inBlock:
			inBlock = false
			continue
		case strings.HasPrefix(line, "require "):
			fields := strings.Fields(strings.TrimPrefix(line, "require "))
			if len(fields) >= 2 {
				out[fields[0]] = fields[1]
			}
		case inBlock:
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				out[fields[0]] = fields[1]
			}
		}
	}
	return out, nil
}

// findProjectRoot / readProtoTree forward to internal/core (the
// shared infra layer). They stay as package-local shims so the many
// in-package callers keep compiling during the cmd/internal layering
// migration; new cmd/* and internal/* packages call core directly.
func findProjectRoot() (string, error) { return core.FindProjectRoot() }

func readProtoTree(root, protoDir string) ([]*codegenpb.ProtoFile, error) {
	return core.ReadProtoTree(root, protoDir)
}

// formatCodegenError extracts the typed CodegenError detail (if
// present) from a gRPC status and renders a multi-line error
// the user can act on. Falls back to the bare gRPC message
// when no typed detail is attached.
func formatCodegenError(err error) error {
	st, ok := status.FromError(err)
	if !ok {
		return err
	}
	for _, d := range st.Details() {
		ce, ok := d.(*codegenpb.CodegenError)
		if !ok {
			continue
		}
		var b strings.Builder
		fmt.Fprintf(&b, "codegen %s [%s]: %s", st.Code(), stageLabel(ce.GetStage()), st.Message())
		if ce.GetFilename() != "" {
			fmt.Fprintf(&b, "\n  in %s", ce.GetFilename())
			if ce.GetServiceName() != "" {
				fmt.Fprintf(&b, " · %s", ce.GetServiceName())
				if ce.GetMethodName() != "" {
					fmt.Fprintf(&b, ".%s", ce.GetMethodName())
				}
			}
		}
		for _, diag := range ce.GetDiagnostics() {
			if diag.GetMessage() != "" {
				fmt.Fprintf(&b, "\n  - %s", diag.GetMessage())
			}
			if diag.GetWhy() != "" {
				fmt.Fprintf(&b, "\n      why: %s", diag.GetWhy())
			}
			if diag.GetFix() != "" {
				fmt.Fprintf(&b, "\n      fix: %s", diag.GetFix())
			}
		}
		return fmt.Errorf("%s", b.String())
	}
	return err
}

// stageLabel renders the Stage enum in human-friendly form for
// CLI output.
func stageLabel(s codegenpb.Stage) string {
	name := s.String()
	name = strings.TrimPrefix(name, "STAGE_")
	return strings.ToLower(name)
}

// readGoModule forwards to internal/core (shared infra). Kept as a
// package-local shim during the cmd/internal layering migration.
func readGoModule(root, genDir string) string { return core.ReadGoModule(root, genDir) }

// DialectFromConnectionName picks the dialect from the
// connection-name `<domain>-<dialect>` suffix — the same
// convention the connection name follows everywhere (the
// dialect itself is declared in proto's (w17.module).connection,
// never stored in the lock). Excludes nats / s3, which don't
// appear in compose.w17.yaml as per-connection services (nats
// has its own block, s3 is versionless managed infrastructure).
func DialectFromConnectionName(name string) (string, bool) {
	for _, suffix := range []string{"postgres", "mysql", "redis"} {
		if strings.HasSuffix(name, "-"+suffix) {
			return suffix, true
		}
	}
	return "", false
}

// ConnectionDomain returns the segment before the first `-`
// in a `<domain>-<role>` connection name (e.g. "forge-postgres"
// → "forge"). Used for the PG init-dir mount path + the
// default user/db credentials in the dev compose.
func ConnectionDomain(name string) string {
	if i := strings.IndexByte(name, '-'); i > 0 {
		return name[:i]
	}
	return name
}

// generatedMarkerRe matches every "generated, do not edit" banner codegen
// writes, in any comment style. The families, as the generators spell them:
//
//   - `Code generated <tool>. DO NOT EDIT.` — the Go convention; w17's own
//     variants (`by w17`, `by w17ctl`, `by wandering-compiler …`, `by w17
//     plugin staging …`, `by fasttmplgen …`) and protoc-gen-go's pb banner;
//   - `Generated by w17 codegen[ — <file>]. DO NOT EDIT.` — compose.w17.yaml,
//     w17/rsync.ignore, every bundle Dockerfile, .env.defaults …;
//   - `Generated by wandering-compiler eventbus codegen. DO NOT EDIT.`;
//   - the same with `DO NOT EDIT.` on the NEXT line (the eventbus and gateway
//     Go generators, the ACL lock embed);
//   - `generated by w17ctl projectmap. DO NOT EDIT.` — w17/map/, w17/AGENTS.md,
//     whose first line names the file before it;
//   - `(GENERATED — DO NOT EDIT; refresh with `w17ctl guide`)` — w17/specs/;
//   - `Generated by wandering-compiler client generator` — the FE client
//     banner, which says no DO NOT EDIT at all.
//
// A banner that INVITES edits (`Generated by w17 codegen. Adjust as needed.`,
// `… ; .env is yours to edit`) is deliberately not one: such a file is the
// author's to change, and codegen's record of what it wrote decides it.
//
// The `.{0,16}` prefix bounds a match to a comment opener at line start
// (`//`, `#`, `--`, `<!--`, `/*` + space), so prose that merely mentions the
// phrase mid-line never matches. TestGeneratedMarker_EveryBannerInTheExamples
// holds this list to the generated example trees.
var generatedMarkerRe = regexp.MustCompile(`(?m)` +
	`^.{0,16}(?:Code generated|Generated by (?:w17|wandering-compiler)\b)[^\n]*(?:\n.{0,16})?DO NOT EDIT` +
	`|^.{0,16}Generated by wandering-compiler client generator` +
	`|^.{0,48}generated by w17ctl projectmap\. DO NOT EDIT` +
	`|^# [^\n]*\(GENERATED — DO NOT EDIT; refresh with`)

// hasGeneratedMarker reports whether the file's head carries the
// generated-code banner. Only the first 4 KiB is read — the banner is a
// top-of-file convention. An unreadable file is treated as unmarked (never
// pruned).
// infraMarkerRe is the infra target's own banner:
// every file it renders under deploy/ and .github/workflows carries it.
var infraMarkerRe = regexp.MustCompile(`Code generated by w17 \(infra target [a-z0-9-]+\)`)

func hasInfraMarker(path string) bool {
	f, err := os.Open(path) // #nosec G304 -- a path under a server-supplied, ValidateRel-guarded root
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, 4096)
	n, _ := f.Read(head)
	return infraMarkerRe.Match(head[:n])
}

func hasGeneratedMarker(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, 4096)
	n, _ := f.Read(head)
	return generatedMarkerRe.Match(head[:n])
}

// pruneStale is codegen's orphan prune: it removes a file only when an
// EARLIER run wrote it — the record (written_manifest.go) lists it — this run
// did not, and its digest still matches what codegen left. A banner alone is
// not enough: a person's copy of a generated file (a Dockerfile.custom copied
// from the bundle's Dockerfile; a compose.prod.yaml from compose.w17.yaml
// under a client root of `.`; their own .pb.go there) carries the banner it
// was copied with, and the prune deleted it on every codegen. A recorded file
// edited since is left in place and said so.
//
// Without a record from an earlier run (the first run after an upgrade, a
// fresh clone) nothing is pruned: nothing says which of the banner-carrying
// files codegen wrote. That run writes the record, and the next one prunes.
// A leftover from before the record is therefore never pruned automatically;
// deleting it by hand is the way.
//
// The infrastructure's roots (deploy/, .github/workflows) are shared with
// files people own, so they also require the infra target's OWN banner, not
// the general one: a w17 file a person copied into .github/workflows (the
// w17/ci/ templates say to) carries the general banner and is theirs.
//
// The generate-once scaffolds of something no longer generated are pruned
// by pruneScaffolds, which runs with or without a record.
func pruneStale(root string, cleanPaths, prunePaths []string, kept map[string]bool, servicesDir string, hadRecord bool, stdout io.Writer) error {
	var record *writtenManifest
	if hadRecord {
		var err error
		if record, err = loadWrittenManifest(root); err != nil {
			return fmt.Errorf("prune orphans: %w", err)
		}
	}
	s, err := pruneScaffolds(root, cleanPaths, kept, record, stdout)
	if err != nil {
		return fmt.Errorf("prune orphans: %w", err)
	}
	if record == nil {
		if s > 0 {
			fmt.Fprintf(stdout, "codegen: pruned %d stale generated file(s)\n", s)
		}
		return nil
	}
	n, err := pruneOrphansRecorded(root, cleanPaths, kept, func(p string) bool {
		return hasGeneratedMarker(p) || stagedPluginFile(root, servicesDir, p)
	}, record, stdout)
	if err != nil {
		return fmt.Errorf("prune orphans: %w", err)
	}
	m, err := pruneOrphansRecorded(root, prunePaths, kept, hasInfraMarker, record, stdout)
	if err != nil {
		return fmt.Errorf("prune orphans: %w", err)
	}
	// A partner API's directory (api/<domain>/<surface>/) holds JSON — a
	// contract and its schemas — which carries no banner, so the record is
	// the whole proof: a file an earlier run wrote there, unchanged since,
	// that this run did not write (the partner block or a listed schema was
	// removed, the surface renamed) goes. Anything else under api/ is the
	// author's and stays.
	a, err := pruneOrphansRecorded(root, []string{partnerAPIRoot}, kept, func(string) bool { return true }, record, stdout)
	if err != nil {
		return fmt.Errorf("prune orphans: %w", err)
	}
	if n+m+s+a > 0 {
		fmt.Fprintf(stdout, "codegen: pruned %d stale generated file(s)\n", n+m+s+a)
	}
	return nil
}

// partnerAPIRoot is where codegen writes partner APIs' directories,
// api/<domain>/<surface>/.
const partnerAPIRoot = "api"

// scaffoldMarkerRe is the banner of a generate-once Go body (a CLI
// command's, gateway/generator/cli_gen.go): codegen's at birth, the
// author's from then on.
var scaffoldMarkerRe = regexp.MustCompile(`(?m)^// Generated once by w17 codegen, then OWNED BY YOU`)

// pruneScaffolds handles the generate-once files of something this run no
// longer generates — a removed CLI command's body is the common one. Such a
// body calls the command's client and names its request type, so once the
// RPC is gone it no longer compiles, and the bundle's build fails in a file
// that is in neither the protos nor git (the services tree is ignored).
//
// It is the author's file, so it is deleted only when codegen's record says
// it still holds exactly the bytes codegen created (writtenManifest.Scaffolds):
// there is no edit to lose. One that was edited, or that predates the record,
// is left in place and named when it carries the scaffold banner, so the
// build error that follows points somewhere.
func pruneScaffolds(root string, cleanPaths []string, kept map[string]bool, record *writtenManifest, stdout io.Writer) (int, error) {
	removed := 0
	for _, r := range cleanPaths {
		if err := pathguard.ValidateRel(r); err != nil {
			return removed, fmt.Errorf("server clean-root %q escapes the project root: %w", r, err)
		}
		base := filepath.Join(root, filepath.FromSlash(r))
		if info, err := os.Stat(base); err != nil || !info.IsDir() {
			continue
		}
		var emptied []string
		walkErr := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if n := d.Name(); n == "node_modules" || n == "vendor" {
					return filepath.SkipDir
				}
				return nil
			}
			rel, relErr := filepath.Rel(root, p)
			if relErr != nil {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			if kept[relSlash] {
				return nil
			}
			if record != nil {
				if want, ok := record.Scaffolds[relSlash]; ok {
					if got, err := fileDigest(p); err == nil && got == want {
						if rmErr := os.Remove(p); rmErr != nil {
							return fmt.Errorf("prune orphan %s: %w", relSlash, rmErr)
						}
						removed++
						emptied = append(emptied, filepath.Dir(p))
						fmt.Fprintf(stdout, "pruned stale %s\n", relSlash)
						return nil
					}
				}
			}
			if hasScaffoldMarker(p) {
				fmt.Fprintf(stdout, "left in place: %s (generated once for something this run no longer generates, "+
					"and yours since; delete it if that is gone — it may no longer compile)\n", relSlash)
			}
			return nil
		})
		if walkErr != nil {
			return removed, walkErr
		}
		removeEmptiedDirs(base, emptied)
	}
	return removed, nil
}

func hasScaffoldMarker(path string) bool {
	f, err := os.Open(path) // #nosec G304 -- a path under a ValidateRel-guarded clean root
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, 4096)
	n, _ := f.Read(head)
	return scaffoldMarkerRe.Match(head[:n])
}

// pruneOrphans deletes stale w17-generated files left behind when a surface
// shrinks (a removed service, a renamed generated file). Codegen emits the
// COMPLETE generated set every run, so any file under a generated root that
// (1) the current run did NOT emit and (2) still carries the w17 generated-code
// marker is an orphan from a prior surface. All THREE guards — generated-root
// scope, absent-from-write-set, generated-marker — must hold before a file is
// removed, so hand-written facade code (lives in srcgo/, never under a generated
// root), locally produced artifacts (go.sum / go.work.sum — no marker), and
// write-if-missing scaffolds (in the write set) are never touched. Returns the
// number of files removed.
func pruneOrphans(root string, roots []string, kept map[string]bool, servicesDir string, stdout io.Writer) (int, error) {
	return pruneOrphansMarked(root, roots, kept, func(p string) bool {
		return hasGeneratedMarker(p) || stagedPluginFile(root, servicesDir, p)
	}, stdout)
}

// stagedPluginFile reports whether `p` lives in a bundle's staged plugin tree.
//
// That tree is staging's alone — every file in it is a copy of a plugin's
// source, written by codegen — so a file there that this run did not write is
// an orphan whether or not it carries a header. It has to be decided by PATH:
// staged copies carried no generated header until 2026-10-03, so every copy
// staged before that (a feature since switched off, a file the plugin has
// since deleted) would otherwise stay in a committed bundle for good — one
// project held 25 test files nothing had produced for two weeks, and a
// switched-off feature's handler left behind does not compile.
//
// ANCHORED at the project's services dir (the lock's services_dir): a match
// anywhere deeper — a `services/x/src/plugins/y/` inside some node_modules or
// vendor tree under a service — is not staging's, and the path rule deletes
// without asking the file anything.
func stagedPluginFile(root, servicesDir, p string) bool {
	if servicesDir == "" {
		return false
	}
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	prefix := strings.TrimSuffix(filepath.ToSlash(filepath.Clean(servicesDir)), "/") + "/"
	rest, ok := strings.CutPrefix(filepath.ToSlash(rel), prefix)
	if !ok {
		return false
	}
	// <service>/src/plugins/<activation>/<file…>
	parts := strings.SplitN(rest, "/", 5)
	return len(parts) == 5 && parts[1] == "src" && parts[2] == "plugins" && parts[0] != "" && parts[3] != "" && parts[4] != ""
}

// clientMarkerRe is the FE client generator's banner ALONE — not the general
// `Code generated … DO NOT EDIT`.
var clientMarkerRe = regexp.MustCompile(`(?m)^.{0,16}Generated by wandering-compiler client generator`)

// hasClientMarker reports whether the file's head carries the FE client
// generator's own banner. `target client generate` prunes with THIS, not with
// hasGeneratedMarker: its write set is only the client trees, and a client's
// output_root may contain other generated roots (`.` is a legal client root,
// and so is `web` beside grpc_clients at `web/grpc`) — the general banner
// would make every service, pb and grpc-client file there an "orphan" of a
// run that never emits them.
func hasClientMarker(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, 4096)
	n, _ := f.Read(head)
	return clientMarkerRe.Match(head[:n])
}

// pruneOrphansMarked is pruneOrphans with the "is this ours" test supplied: a
// caller whose write set covers only some generators must sweep only what
// those generators mark.
func pruneOrphansMarked(root string, roots []string, kept map[string]bool, marked func(string) bool, stdout io.Writer) (int, error) {
	return pruneOrphansRecorded(root, roots, kept, marked, nil, stdout)
}

// pruneOrphansRecorded is pruneOrphansMarked gated by codegen's record: with
// a record, a file is removed only when the record lists it and its digest
// still matches (see pruneStale); nil applies the marker alone, which is
// what `target client generate` — whose writes keep no record — still does.
//
// Neither descends into node_modules or vendor: those trees are installed by
// a package manager, never written by codegen, and a dependency carrying a
// `Code generated` banner is the norm there.
func pruneOrphansRecorded(root string, roots []string, kept map[string]bool, marked func(string) bool, record *writtenManifest, stdout io.Writer) (int, error) {
	removed := 0
	for _, r := range roots {
		// The clean roots are SERVER-SUPPLIED (view.GetCleanPaths()); guard each
		// before walking + removing under it, consistent with the explicit
		// delete ops above. ValidateRel permits `.` (the project root is a
		// legitimate clean root) but rejects `..`/absolute escapes, so the
		// marker-gated os.Remove sweep can never reach outside the project.
		if err := pathguard.ValidateRel(r); err != nil {
			return removed, fmt.Errorf("server clean-root %q escapes the project root: %w", r, err)
		}
		base := filepath.Join(root, filepath.FromSlash(r))
		info, err := os.Stat(base)
		if err != nil || !info.IsDir() {
			continue
		}
		var emptied []string
		walkErr := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if n := d.Name(); n == "node_modules" || n == "vendor" {
					return filepath.SkipDir
				}
				return nil
			}
			rel, relErr := filepath.Rel(root, p)
			if relErr != nil {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			if kept[relSlash] || !marked(p) {
				return nil
			}
			if record != nil {
				if _, ok := record.Files[relSlash]; !ok {
					return nil // codegen never wrote it: not its to delete
				}
				if !record.wrote(relSlash, p) {
					fmt.Fprintf(stdout, "left in place: %s (edited since codegen wrote it; delete it if it is not needed)\n", relSlash)
					return nil
				}
			}
			if rmErr := os.Remove(p); rmErr != nil {
				return fmt.Errorf("prune orphan %s: %w", relSlash, rmErr)
			}
			removed++
			emptied = append(emptied, filepath.Dir(p))
			fmt.Fprintf(stdout, "pruned stale %s\n", relSlash)
			return nil
		})
		if walkErr != nil {
			return removed, walkErr
		}
		removeEmptiedDirs(base, emptied)
	}
	return removed, nil
}

// removeEmptiedDirs removes the directories a prune left empty — a removed
// egress client's `pb/clients/<name>/`, whose files went one by one — from
// each pruned file's directory up to, never including, base. Only directories
// that held a pruned file are tried, and os.Remove refuses a non-empty one, so
// nothing the author keeps there (or an empty directory nobody pruned into)
// is touched.
func removeEmptiedDirs(base string, dirs []string) {
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, d := range dirs {
		for d != base && strings.HasPrefix(d, base+string(filepath.Separator)) {
			if os.Remove(d) != nil {
				break
			}
			d = filepath.Dir(d)
		}
	}
}

// orphanedDBInitWarnings reports `db/init/<domain>/*.sql` files that nothing
// applies any more.
//
// The generated README in that directory already explains that the schema
// moved out, and names the hazard the move removed: "a database could be built
// by a path no migration claimed". It does not look at what is sitting next to
// it. A consumer had a 1969-line `01_schema.sql` there, left from before the
// change, and their e2e suite was green BECAUSE of it — the document describing
// the hazard was in the same folder as the hazard.
//
// A warning, not a deletion: the file is the project's, and deleting it would
// have turned that green suite red with no explanation. Their ask was exactly
// this and no more.
//
// `00_extensions.sql` is NOT orphaned — `CREATE EXTENSION` is the platform's
// pre-apply step and deliberately stays, which is also why the generated
// compose now mounts that ONE file rather than the directory. Warning about it
// would teach the reader to ignore the warning.
func orphanedDBInitWarnings(root string) []string {
	domains, err := filepath.Glob(filepath.Join(root, "db", "init", "*"))
	if err != nil {
		return nil
	}
	var out []string
	for _, dir := range domains {
		sqls, err := filepath.Glob(filepath.Join(dir, "*.sql"))
		if err != nil {
			continue
		}
		for _, f := range sqls {
			if filepath.Base(f) == "00_extensions.sql" {
				continue
			}
			rel, rerr := filepath.Rel(root, f)
			if rerr != nil {
				rel = f
			}
			// Name the file. A warning that says "some file somewhere" costs
			// the reader the same search it was written to save.
			out = append(out, fmt.Sprintf(
				"%s is not applied by anything.\n"+
					"  why: the schema is no longer generated into db/init — `w17ctl stack build` reconciles a\n"+
					"       store against your protos, and `fixtures apply` seeds it. This file only still runs\n"+
					"       if something feeds the directory to a database by hand; the generated compose mounts\n"+
					"       00_extensions.sql alone, so a stack built from it ignores this.\n"+
					"  fix: delete it once you have confirmed nothing you own applies it, or move it out of\n"+
					"       db/init/ if you apply it yourself. It is your file — codegen will not remove it.",
				rel))
		}
	}
	return out
}

// chunkBudget is how many bytes of files one request message carries.
//
// Well under gRPC's 4 MiB default so the cap is never the thing that decides,
// and large enough that a big tree is tens of messages rather than thousands
// — each message costs a round of framing, and the point of chunking is the
// ceiling, not throughput.
const chunkBudget = 1 << 20

// sendProtoChunks streams the proto tree and the generated-Go tree in
// budget-sized messages.
//
// A single file larger than the budget still goes in a message of its own:
// splitting a FILE would mean the server had to reassemble it, which is a
// second protocol for no gain — the cap is 4 MiB and no proto file
// approaches it.
func sendProtoChunks(stream codegenpb.CodegenService_GenerateProjectClient, files, genFiles []*codegenpb.ProtoFile) error {
	send := func(batch []*codegenpb.ProtoFile, gen bool) error {
		if len(batch) == 0 {
			return nil
		}
		msg := &codegenpb.GenerateProjectRequest{}
		if gen {
			msg.GenFiles = batch
		} else {
			msg.Files = batch
		}
		return stream.Send(msg)
	}
	for _, set := range []struct {
		files []*codegenpb.ProtoFile
		gen   bool
	}{{files, false}, {genFiles, true}} {
		var batch []*codegenpb.ProtoFile
		var budget int
		for _, f := range set.files {
			if len(batch) > 0 && budget+len(f.GetContents()) > chunkBudget {
				if err := send(batch, set.gen); err != nil {
					return err
				}
				batch, budget = nil, 0
			}
			batch = append(batch, f)
			budget += len(f.GetContents())
		}
		if err := send(batch, set.gen); err != nil {
			return err
		}
	}
	return nil
}

// formatIncoming formats the Go the console generated and reports which files
// this project already holds in exactly that form.
//
// ⚠️ It returns a SKIP SET rather than a shorter write set, and that
// distinction is load-bearing. `writes` is also what the orphan prune reads to
// decide what this run emitted — "codegen emits the COMPLETE generated set
// every run", so a generated file missing from it is a leftover and is
// deleted. Dropping the unchanged files from `writes` pruned 167 pb files on
// the second run of an unchanged project. Observed, not reasoned about.
func formatIncoming(root string, writes []*codegenpb.GeneratedFile, mode gofmtc.Mode) (map[string]bool, gofmtc.Result, error) {
	staged := make([]*gofmtc.File, len(writes))
	for i, w := range writes {
		staged[i] = &gofmtc.File{Path: w.GetRelativePath(), Contents: w.GetContents(), Formatted: w.GetFormatted()}
	}
	res, err := gofmtc.ApplyMode(root, staged, mode)
	if err != nil {
		return nil, res, err
	}
	unchanged := make(map[string]bool, res.Skipped)
	for i, f := range staged {
		if f.Skip {
			unchanged[filepath.ToSlash(f.Path)] = true
			continue
		}
		writes[i].Contents = f.Contents
	}
	return unchanged, res, nil
}

// PinFingerprintOf exposes the go.mod stamp reader to the verify package,
// which runs the release gate. Same file read, same "" for a pre-stamp
// bundle; exported rather than duplicated so the two readers cannot drift on
// what the stamp looks like.
func PinFingerprintOf(path string) string { return pinFingerprintOf(path) }

// ReadDepVersions exposes the project's own go.mod pins. The release gate
// sends them so the console can compute the fingerprint a render WOULD
// produce: a bundle's pin set is a merge of these and the compiler's, and an
// expectation built from the compiler's alone would refuse every project that
// pins anything itself.
func ReadDepVersions(root, genDir string) (*codegenpb.DepVersions, error) {
	return readDepVersions(root, genDir)
}

// noticeStaleRenders prints the rendered fixture seeds that no longer match
// their fixtures or the schema they were rendered against, with the command
// that fixes it. Non-fatal — codegen did its job; `verify` is where this fails
// a build. Silent when there is nothing to compare (no render manifest yet) or
// nothing stale.
func noticeStaleRenders(root string) {
	stale, err := migrate.StaleRenders(filepath.Join(root, "w17", "fixtures"))
	if err != nil || len(stale) == 0 {
		return
	}
	fmt.Fprintf(core.Stdout, "codegen: %d rendered fixture seed(s) no longer match their fixtures or schema:\n%s\n",
		len(stale), migrate.FormatStaleRenders(stale))
}

// currentSchemaFn computes what each rendered seed would be rendered against
// now. A package var so tests run without a console.
var currentSchemaFn = fixtureschema.Current

// refreshCurrentSchema writes w17/fixtures/.current-schema.json: per rendered
// seed, the schema provenance a render of its fixture would record against the
// schema this codegen generated. The binary built from this codegen applies
// its seeds to exactly that schema, and has no console to ask, so this file is
// how its `fixtures apply` tells a seed rendered against another one.
//
// Silent when there is no render manifest, and when the console sends no
// schema provenance (older consoles). An error — the console failing to
// answer, or answering with a fault rather than a verdict on the fixture —
// writes nothing and is returned: codegen fails on it (the generated code is
// on disk by then).
func refreshCurrentSchema(root, protoDir, console string) error {
	rendered := filepath.Join(root, "w17", "fixtures")
	name := filepath.Join("w17", "fixtures", migrate.CurrentSchemaName)
	cur, err := currentSchemaFn(context.Background(), rendered, root, protoDir, console)
	if err != nil {
		return fmt.Errorf("codegen: the code is generated, but the rendered fixture seeds could not be checked against the schema, so %s was not refreshed: %w", name, err)
	}
	if cur == nil {
		return nil
	}
	if prev, ok, rerr := migrate.ReadCurrentSchema(rendered); rerr == nil && ok && migrate.SameCurrentSchema(prev, cur) {
		return nil // byte-stable: an unchanged schema rewrites nothing
	}
	if err := migrate.WriteCurrentSchema(rendered, cur); err != nil {
		return fmt.Errorf("codegen: write %s: %w", name, err)
	}
	return nil
}

// noticeStaleGuide prints one line when the project's root AGENTS.md was
// written by an older w17ctl than the one running.
//
// Best-effort throughout: no AGENTS.md (the adopter never ran `w17ctl guide`),
// an unreadable one, or a file with no version stamp all yield silence. The
// only thing worth saying is "this describes a client you no longer have", and
// that is the one case a stamp can establish.
func noticeStaleGuide(root string) {
	body, err := os.ReadFile(filepath.Join(root, "AGENTS.md"))
	if err != nil {
		return
	}
	if msg := guidestamp.StaleNotice(body); msg != "" {
		fmt.Fprintln(core.Stdout, msg)
	}
}

// privateCertsRel is where the private PKI's dev material lives: beside the
// lock, w17/certs/private (the bundles mount it as ../../certs/private).
func privateCertsRel(servicesDir string) string {
	return filepath.Join(filepath.Dir(filepath.Clean(servicesDir)), "certs", "private")
}

// ensurePrivatePKI mints a dev leaf for each identity the private proxy's
// identities.txt lists (`<file name> <URI SAN> [<DNS SAN>…]`), signed by one
// dev CA, into w17/certs/private. Kept when still valid; a project without a
// private surface has no list and nothing happens. Returns the leaves written.
func ensurePrivatePKI(root, servicesDir string) (int, error) {
	if servicesDir == "" {
		return 0, nil
	}
	list, err := os.ReadFile(filepath.Join(root, servicesDir, "private-proxy", "identities.txt"))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	dir := filepath.Join(root, privateCertsRel(servicesDir))
	minted := 0
	for _, ln := range strings.Split(string(list), "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		f := strings.Fields(ln)
		if len(f) < 2 {
			return minted, fmt.Errorf("private PKI: identities.txt line %q is not <name> <uri> [<dns>…]", ln)
		}
		written, err := certgen.EnsureIdentity(dir, f[0], f[1], f[2:])
		if err != nil {
			return minted, fmt.Errorf("private PKI: %w", err)
		}
		for _, w := range written {
			if strings.HasSuffix(w, ".crt") && filepath.Base(w) != "ca.crt" {
				minted++
			}
		}
	}
	return minted, nil
}
