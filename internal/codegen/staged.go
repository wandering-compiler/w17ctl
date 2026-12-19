package codegen

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/wandering-compiler/w17ctl/internal/core"
	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
	"github.com/wandering-compiler/sdk/go/tooling/goprojection"
	"github.com/wandering-compiler/sdk/go/tooling/pathguard"

	"github.com/wandering-compiler/w17ctl/internal/gofmtc"
)

// generatedFileWriter returns the per-file sink for a generator RPC's server
// stream: it writes each file under the project root as it arrives (their
// relative paths are project-rooted, e.g. `w17/services/...` for a bundle,
// `proto/domains/.../w17.lock.events.proto` for a lock). The executable bit is
// inferred from a .sh suffix. With `announce` each path is printed as it lands;
// without it the caller summarises the set itself (the specs refresh that rides
// along with codegen, whose own output is already long).
//
// It is a SINK, not a collector, on purpose: the generator RPCs stream so that
// no single gRPC message carries a project's whole output (core.RecvGeneratedFiles
// explains the cap this removes). Buffering the stream here to write it
// afterwards would put that limit straight back, on the client's side of the
// wire.
func generatedFileWriter(root string, announce bool) func(*codegenpb.GeneratedFile) error {
	return func(f *codegenpb.GeneratedFile) error {
		// The relative path is SERVER-SUPPLIED. Route it through the shared
		// containment guard (same boundary applyWriteOps enforces) so a
		// compromised/buggy console cannot escape the project root via a `..`
		// traversal or an absolute path — which, combined with the .sh→0755
		// bit below, would otherwise let it drop an executable anywhere.
		// containedJoin: the shared guard, .git/ and the assistants', editors'
		// and tools' configuration refused (confinement.go).
		dst, err := containedJoin(root, f.GetRelativePath())
		if err != nil {
			return err
		}
		// The console stopped formatting, so every path that writes what it
		// sent has to. This is NOT the codegen op stream — it serves the
		// standalone RPCs (`target client add`, `guide`) — and each of them
		// writes Go the same way, which is how the op stream's formatter
		// being the only one would have shipped unformatted clients.
		body, ferr := gofmtc.SourceIfGo(f.GetRelativePath(), f.GetContents())
		if ferr != nil {
			return ferr
		}
		f.Contents = body
		// Same rule as the codegen write pass: a body whose only difference
		// from the file on disk is its own generation timestamp is not a
		// change, and writing it produces a diff every run and a conflict in
		// every parallel PR. This path is where the client manifests come
		// through, which is where the churn was actually visible.
		if unchangedApartFromTimestamp(dst, f.GetContents()) {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", filepath.Dir(dst), err)
		}
		mode := os.FileMode(fileMode(f.GetRelativePath()))
		if err := os.WriteFile(dst, f.GetContents(), mode); err != nil {
			return fmt.Errorf("write %s: %w", dst, err)
		}
		if announce {
			fmt.Fprintf(core.Stdout, "wrote %s\n", f.GetRelativePath())
		}
		return nil
	}
}

// GenerateClientViaConsole renders the FE client tree(s) and writes them under
// each client's output_root. The console describes the lock and PLACES the run
// (PLACEMENT_OP_GENERATE_CLIENT); the generation itself runs on a codegen
// worker, like `codegen` — the console serves no generating RPC. The worker is
// sent the lock the console signed at placement: the FE generator verifies the
// lock it stages, and a worker holds no key to sign one.
func GenerateClientViaConsole(root, console, protoDir, lockPath string) error {
	files, err := core.ReadProtoTree(root, protoDir)
	if err != nil {
		return err
	}
	lockBytes, err := os.ReadFile(lockPath)
	if err != nil {
		return fmt.Errorf("read lock: %w", err)
	}
	addr, err := core.ResolveConsoleAddr(console)
	if err != nil {
		return err
	}
	cl, conn, err := core.DialCodegen(addr)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	// The languages dir comes from the console's lock projection (the client
	// holds no lock types).
	dctx, dcancel := core.ClientCtx()
	view, err := cl.DescribeLock(dctx, &codegenpb.DescribeLockRequest{Lock: lockBytes})
	dcancel()
	if err != nil {
		return fmt.Errorf("describe lock: %w", err)
	}

	// Plugin-activated projects need the module path server-side so the FE
	// generator can expand plugin proto placeholders (the server stages
	// only protos, not the project go.mod).
	goModule := core.ReadGoModule(root, core.DefaultGenDir)
	// The catalogs stay on this machine from v0.3: the engine is told their
	// names, leaves a placeholder where each table goes, and the table is
	// baked here (catalogbake). An older engine is sent the on-disk .po
	// catalogs (already merged) so it bakes a populated i18n.ts — it stages
	// only protos+lock otherwise.
	languagesDir := view.GetLanguagesDir()

	// Record what this run wrote, then prune each client tree of generated
	// files it did NOT write — the rule codegen applies to every generated
	// root. The stream carries the COMPLETE client set, so a file of the
	// surface a client used to name, or of a method since removed, is an
	// orphan. Only the clients' own output roots are swept, and only files
	// carrying the CLIENT generator's banner: a hand-written file survives, and
	// so does any other generator's output a client root happens to contain
	// (`.` is a legal client root) — this run never emits those.
	//
	// The files are COLLECTED while the run is live and written only once it
	// has finished cleanly, the way `codegen` buffers its op stream: a worker
	// lost mid-run (and re-run on a new placement), a compiler refusal or a
	// broken stream leaves the client trees exactly as they were, instead of
	// half-rewritten.
	var got []*codegenpb.GeneratedFile
	start := &codegenpb.PlaceGenerateStart{
		Lock: lockBytes, ProtoLines: ProtoLines(files), Op: codegenpb.PlacementOp_PLACEMENT_OP_GENERATE_CLIENT,
	}
	uploadPo := false // set when an engine did not confirm client_bakes_catalogs
	bakes := false    // the run that produced got baked here
	run := func(ctx context.Context, worker codegenpb.CodegenServiceClient, signedLock []byte) error {
		got = nil // a re-run starts afresh
		bakes = !uploadPo && clientMergesCatalogs(engineOf(ctx))
		stream, err := worker.GenerateClient(ctx)
		if err != nil {
			return err
		}
		header := &codegenpb.GenerateClientRequest{Lock: signedLock, GoModule: goModule}
		if bakes {
			header.ClientBakesCatalogs = true
			header.CatalogPaths = listCatalogPaths(root, languagesDir)
		} else {
			header.PoFiles = readExistingPo(root, languagesDir)
		}
		// Header alone, then the tree in chunks: one message cannot hold
		// it past ~95k lines of proto (see core.SendProtoChunks).
		if err := stream.Send(header); err != nil {
			return core.RecvStatus(stream, err)
		}
		if err := core.SendProtoChunks(files,
			func(b []*codegenpb.ProtoFile) *codegenpb.GenerateClientRequest {
				return &codegenpb.GenerateClientRequest{Files: b}
			}, stream.Send); err != nil {
			return core.RecvStatus(stream, err)
		}
		if err := stream.CloseSend(); err != nil {
			return core.RecvStatus(stream, err)
		}
		confirmed, first := false, true
		_, err = core.RecvGeneratedFiles(stream, func(f *codegenpb.GeneratedFile) error {
			// The engine confirms client_bakes_catalogs with its first
			// message, which is not a file. Anything else first: it ignored
			// the flag and baked empty tables.
			if f.GetCatalogMode() != nil {
				confirmed = confirmed || (first && bakes)
				first = false
				return nil
			}
			if bakes && first {
				return errCatalogModeUnconfirmed
			}
			first = false
			got = append(got, f)
			return nil
		})
		if err == nil && bakes && !confirmed {
			return errCatalogModeUnconfirmed
		}
		return err
	}
	err = RunOnWorker(core.PlacerFn(conn), start, core.Stdout, run)
	if errors.Is(err, errCatalogModeUnconfirmed) {
		fmt.Fprintln(core.Stdout, "client generate: the codegen engine bakes the translation catalogs itself — running again with them uploaded")
		uploadPo = true
		err = RunOnWorker(core.PlacerFn(conn), start, core.Stdout, run)
	}
	if err != nil {
		return err
	}
	// The tables the engine left placeholders for, baked from the catalogs
	// on disk — the per-domain ones the engine named, never an admin's.
	if bakes {
		if err := mergeAndBakeCatalogs(root, got); err != nil {
			return fmt.Errorf("client generate: %w", err)
		}
	}
	// Every path is checked before the first file is written, so a set the
	// server got wrong is refused whole rather than half-applied.
	for _, f := range got {
		if _, err := pathguard.Join(root, f.GetRelativePath()); err != nil {
			return fmt.Errorf("server file path %q escapes the project root: %w", f.GetRelativePath(), err)
		}
	}
	kept := map[string]bool{}
	write := generatedFileWriter(root, true)
	for _, f := range got {
		kept[filepath.ToSlash(filepath.Clean(f.GetRelativePath()))] = true
		if err := write(f); err != nil {
			return err
		}
	}
	recordClientWrites(root, got)
	var roots []string
	for _, c := range view.GetClients() {
		if r := c.GetOutputRoot(); r != "" {
			roots = append(roots, r)
		}
	}
	n, err := pruneOrphansMarked(root, roots, kept, hasClientMarker, core.Stdout)
	if err != nil {
		return fmt.Errorf("prune client trees: %w", err)
	}
	if n > 0 {
		fmt.Fprintf(core.Stdout, "client generate: pruned %d stale generated file(s)\n", n)
	}
	return nil
}

// recordClientWrites puts what `target client generate` wrote into codegen's
// record. The client trees are codegen's output too (their roots are among
// its clean paths); left out, the next `codegen` finds a file it recorded
// with other bytes and refuses it as edited (a regenerated i18n.ts). Only
// into a record that exists and reads: started from this run alone, it would
// name only the client files, and the next codegen would refuse every other
// header-less output as never written by it.
func recordClientWrites(root string, writes []*codegenpb.GeneratedFile) {
	if record, err := loadWrittenManifest(root); err == nil && record != nil {
		recordWrittenManifest(root, writes)
	}
}

// GuideViaConsole fetches the w17 PLATFORM self-description (w17/specs/*) from
// the console's Guide RPC and writes it under the project root. The content is
// generated SERVER-SIDE from the compiler's own vocabulary, so it always
// matches the running compiler — a thin client of any version gets a current
// description. Takes no project input.
func GuideViaConsole(root, console string) error {
	addr, err := core.ResolveConsoleAddr(console)
	if err != nil {
		return err
	}
	cl, conn, err := core.DialCodegen(addr)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := core.ClientCtx()
	defer cancel()
	stream, err := cl.Guide(ctx, &codegenpb.GuideRequest{})
	if err != nil {
		return err
	}
	_, err = core.RecvGeneratedFiles(stream, specsWriter(root, true))
	return err
}

// refreshPlatformSpecs re-fetches w17/specs/* over an ALREADY-DIALED codegen
// client and returns how many files it wrote.
//
// It exists so `w17ctl codegen` can carry the refresh, not just
// `w17ctl guide`. The reference describes the COMPILER's output, so it is
// stale exactly when the compiler has moved — and the loop that moves with
// the compiler is the adoption loop, which runs codegen and has no reason to
// re-run guide. A consumer read an old copy, concluded a shipped annotation
// did not exist, and went looking for a gap that had already been closed.
// Refreshing where the compiler is contacted anyway
// costs one RPC and removes the drift entirely.
func refreshPlatformSpecs(cl core.CodegenConsole, root string) (int, error) {
	ctx, cancel := core.ClientCtx()
	defer cancel()
	stream, err := cl.Guide(ctx, &codegenpb.GuideRequest{})
	if err != nil {
		return 0, err
	}
	return core.RecvGeneratedFiles(stream, specsWriter(root, false))
}

// specsDir is the only directory the platform reference is written into.
const specsDir = "w17/specs/"

// specsWriter writes the platform reference the Guide RPC streams, and
// nothing else.
//
// `w17ctl guide` runs before `init`, in whatever directory the person is in,
// so root can be their home directory. A path the console names is therefore
// held to w17/specs/ under root: a compromised console cannot write
// ~/.bashrc, a .git/ hook or an executable. The reference is Markdown and
// JSON, so every file is 0644, and a w17/ or w17/specs/ that is a symbolic
// link is refused rather than followed out of root.
func specsWriter(root string, announce bool) func(*codegenpb.GeneratedFile) error {
	write := generatedFileWriter(root, announce)
	return func(f *codegenpb.GeneratedFile) error {
		rel := filepath.ToSlash(filepath.Clean(f.GetRelativePath()))
		if !strings.HasPrefix(rel, specsDir) || filepath.Ext(rel) == ".sh" {
			return fmt.Errorf("the console sent %q for the platform reference, which is written only under %s", f.GetRelativePath(), specsDir)
		}
		if _, err := containedJoin(root, rel); err != nil {
			return err
		}
		for _, p := range []string{"w17", "w17/specs", rel} {
			if fi, err := os.Lstat(filepath.Join(root, p)); err == nil && fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("%s is a symbolic link; the platform reference is not written through it", p)
			}
		}
		return write(f)
	}
}

// readGenGoFiles reads the HAND-WRITTEN Go files of the module at
// `<root>/<genDir>` (tests excluded) and returns their PROJECTIONS
// (sdk tooling/goprojection), never the files.
//
// The console derives four facts from a project's hand-written Go: the
// sentences it raises (translation catalogs), its imports (the refusal of an
// import of another domain's tier client, followed through helper packages
// anywhere in the module, which is why the walk is the whole module), the
// generated gRPC clients it calls (the project map's edges), and which
// packages serve gRPC on which listen variable (the infra render). A
// projection is a Go file at the same path holding exactly those: the
// package clause, every import at its own line, the client and NewServer
// selectors, the *_LISTEN_ADDR literals and the sentences. Every console
// engine reads it with the readers it reads the file with. The code itself
// (function bodies, types, every other literal, comments) stays here.
//
// The second result is the sentences the extraction could not read (not a
// constant), which only this machine can now see. The generated tree
// (`<genDir>/gen`), vendor/, testdata/ and dot directories stay out. A file
// carrying the "Code generated … DO NOT EDIT." header elsewhere in the module
// is the developer's own generator's (sqlc, mockgen) and is projected like
// any other: its imports and listen variables are facts of the project (its
// sentences stay out — the projection leaves them to the generator).
// Best-effort: a missing tree yields nil. Paths are project-root-relative.
func readGenGoFiles(root, genDir string) ([]*codegenpb.ProtoFile, []string) {
	base := filepath.Join(root, genDir)
	var files []goprojection.File
	_ = filepath.WalkDir(base, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if path != base && (name == "vendor" || name == "testdata" || name == "node_modules" ||
				strings.HasPrefix(name, ".") || path == filepath.Join(base, "gen")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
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
		files = append(files, goprojection.File{Path: filepath.ToSlash(rel), Contents: body})
		return nil
	})
	if len(files) == 0 {
		return nil, nil
	}
	pr := goprojection.Project(files)
	out := make([]*codegenpb.ProtoFile, 0, len(pr.Files))
	for _, f := range pr.Files {
		out = append(out, &codegenpb.ProtoFile{Filename: f.Path, Contents: f.Contents})
	}
	return out, pr.Warnings
}

// readDockerfiles lists the project's own Dockerfiles, project-root-relative
// and sorted: every file named Dockerfile outside hidden, vendor and
// node_modules directories, the generated services dir and <genDir>/gen.
// The infra render cannot see the disk; it builds a hand-written business
// tier only from a Dockerfile this list shows exists.
func readDockerfiles(root, genDir, servicesDir string) []string {
	skip := map[string]bool{
		filepath.Join(root, filepath.FromSlash(servicesDir)):   servicesDir != "",
		filepath.Join(root, filepath.FromSlash(genDir), "gen"): genDir != "",
	}
	var out []string
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (name == "vendor" || name == "node_modules" || strings.HasPrefix(name, ".") || skip[path]) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "Dockerfile" {
			return nil
		}
		if rel, rerr := filepath.Rel(root, path); rerr == nil {
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(out)
	return out
}
