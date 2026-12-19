// Package schema is the thin client's IR-compile seam: it gathers a
// project's proto file set + entry roots and calls the console's CompileIR
// RPC (the loader, the IR build and plugin staging all run server-side). The client only reads local files;
// the ACL permission catalogue is resolved server-side from the uploaded
// committed ACL lock.
//
// Shared by the schema/migrate/push commands + `stack build` (dev diff
// base) + initiative push (snapshot IR). The IR is handled as OPAQUE bytes
// throughout — the client never decodes it and carries no IR types.
// LoadIRBytes is a package var so tests inject a fake IR
// blob without a live console.
package schema

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/wandering-compiler/w17ctl/internal/core"
	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
)

// LoadIRBytes is the package var production leaves at DefaultLoadIRBytes; tests
// override it to inject a fake IR blob (no live console). It returns the
// compiled IR as OPAQUE bytes — the shape the push path ships straight to the
// public ProjectRegistry.PushSchema (it never decodes the IR client-side).
//
// console is the caller's explicit --console value (empty = fall back to the
// login/compiled-in default via ResolveConsoleAddr). It MUST be threaded: the
// IR compile dials the console just like the push that follows it, so a caller
// that only passes --console (no login, no W17_CONSOLE_ADDR) — e.g. the
// pipeline e2e — would otherwise fail this step with "no console configured"
// while the push step, which does honour --console, was fine.
var LoadIRBytes = DefaultLoadIRBytes

// LoadIRBytesWithDescriptors is the package var production leaves at
// DefaultLoadIRBytesWithDescriptors; tests override it. Same as LoadIRBytes
// but the IR carries a FileDescriptorSet even for relational schemas — the
// compat engine's WIRE + API domains need it (snapshot push, the compat input).
var LoadIRBytesWithDescriptors = DefaultLoadIRBytesWithDescriptors

// DefaultLoadIRBytes builds the project IR via CompileIR (no descriptors) and
// returns the raw marshalled bytes — the client never decodes them. Consumers
// forward the bytes verbatim (push → ProjectRegistry.PushSchema; stack dev
// diff → CodegenService.Plan + checkpoint; fixtures → RenderFixtureSeed). The
// proto dir + default connection are resolved server-side via DescribeLock —
// no client-side lock parsing.
func DefaultLoadIRBytes(ctx context.Context, paths, imports []string, console string) ([]byte, error) {
	return compileIRBytesViaConsole(ctx, paths, imports, console, false)
}

// DefaultLoadIRBytesWithDescriptors is DefaultLoadIRBytes with a
// FileDescriptorSet attached (snapshot push / compat input).
func DefaultLoadIRBytesWithDescriptors(ctx context.Context, paths, imports []string, console string) ([]byte, error) {
	return compileIRBytesViaConsole(ctx, paths, imports, console, true)
}

// compileIRBytesViaConsole gathers the project's proto file set + the entry
// roots and calls the console's CompileIR, returning the raw marshalled IR
// bytes. The loader + ir.Build + plugin staging run server-side; the client
// only reads local files. The console endpoint is the same one codegen dials
// (--console / W17_CONSOLE_ADDR, else the logged-in console, else the
// compiled-in default — core.ResolveConsoleAddr; the lock's w17_url is not
// a source).
func compileIRBytesViaConsole(ctx context.Context, paths, imports []string, console string, includeDescriptors bool) ([]byte, error) {
	// ⚠️ `--import` IS IGNORED, and saying so is the point of this block.
	//
	// The flag is on eight commands and its help promises "additional proto
	// import path(s)". It stopped meaning anything when the IR compile moved
	// server-side: the console loads the vocabulary from its own proto root
	// and resolves everything else out of the uploaded project tree, so an
	// import root computed on the client reaches nobody. The argument arrives
	// here and is never read again.
	//
	// Warned rather than refused. The flag does nothing today, so nobody's
	// working command depends on its effect — but somebody's script may pass
	// it out of habit, and turning that into an error buys them a broken
	// pipeline in exchange for a correction they cannot act on. A line on
	// stderr tells the person who can.
	if len(imports) > 0 {
		fmt.Fprintf(core.Stderr, "w17ctl: --import is ignored (%d path(s)): the console compiles the IR "+
			"and resolves imports from the uploaded proto tree and its own w17 vocabulary. "+
			"Protos your project imports must live under its proto dir.\n", len(imports))
	}
	// A directory is not a root. Sent as one it became "." and the console
	// built the plugin protos alone — a push from that planned a DROP TABLE
	// for every other table of the project. Checked before
	// anything is dialled: it is the caller's mistake, whatever the console.
	for _, p := range paths {
		if info, serr := os.Stat(p); serr == nil && info.IsDir() {
			return nil, fmt.Errorf("--proto %s is a directory; name proto files, or leave --proto out to build the whole project", p)
		}
	}
	root, err := core.FindProjectRoot()
	if err != nil {
		return nil, err
	}

	addr, err := core.ResolveConsoleAddr(console)
	if err != nil {
		return nil, err
	}
	cl, conn, err := core.DialCodegen(addr)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()

	// Resolve the proto dir + default connection server-side (DescribeLock) —
	// no client-side lock parsing. The lock is read from disk as opaque bytes
	// and handed to the console, which applies the Effective* defaults. Done on
	// the same CodegenService conn the CompileIR below uses.
	lockBytes, err := os.ReadFile(filepath.Join(root, "w17", "lock.yaml"))
	if err != nil {
		return nil, fmt.Errorf("read lock: %w", err)
	}
	view, err := cl.DescribeLock(ctx, &codegenpb.DescribeLockRequest{Lock: lockBytes})
	if err != nil {
		return nil, fmt.Errorf("describe lock: %w", err)
	}
	protoDir := view.GetProtoDir()
	protoRoot := filepath.Join(root, protoDir)
	// Resolve symlinks so the entry-path → proto-root relativization below
	// is robust to a symlinked checkout (e.g. macOS /var → /private/var).
	if resolved, rerr := filepath.EvalSymlinks(protoRoot); rerr == nil {
		protoRoot = resolved
	}

	// Upload the whole project proto tree (model + service + types + plugin
	// trees). The server resolves the w17 vocabulary from its own proto
	// root, so it's deliberately not sent.
	files, err := core.ReadProtoTree(root, protoDir)
	if err != nil {
		return nil, err
	}

	// roots = the entry --proto files as wire names (relative to the proto
	// root) — the server loads only these + their transitive imports, so a
	// subset push builds exactly its reachable tables. No paths = no roots =
	// the whole project.
	roots := make([]string, 0, len(paths))
	for _, p := range paths {
		abs, aerr := filepath.Abs(p)
		if aerr != nil {
			return nil, fmt.Errorf("resolve %s: %w", p, aerr)
		}
		if _, serr := os.Stat(abs); serr != nil {
			return nil, fmt.Errorf("%s: %w", p, serr)
		}
		if resolved, rerr := filepath.EvalSymlinks(abs); rerr == nil {
			abs = resolved
		}
		rel, rerr := filepath.Rel(protoRoot, abs)
		if rerr != nil || strings.HasPrefix(rel, "..") {
			return nil, fmt.Errorf("proto %s is not under the project proto dir %s — keep model protos under the proto tree", p, protoRoot)
		}
		roots = append(roots, filepath.ToSlash(rel))
	}

	// Plugin-activation staging needs a Go pb output root (to expand the
	// plugin protos' `@project`/`@pkg` placeholders) + the consuming
	// project's go_module. The full `codegen` path derives stub_targets from
	// the lock server-side; this IR-compile path threads the equivalent: the
	// lock-derived plugin pb root from the view (the same value goPbRoot picks
	// over codegen's stub_targets) + go_module read from the local go.mod (as
	// the codegen path does), under the conventions-global gen dir. Harmless
	// for plugin-free projects — the server only consults these when a domain
	// actually activates a plugin.
	goModule := core.ReadGoModule(root, core.DefaultGenDir)
	req := &codegenpb.CompileIRRequest{
		Files:              files,
		Roots:              roots,
		DefaultConnection:  view.GetDefaultConnection(),
		IncludeDescriptors: includeDescriptors,
		GoModule:           goModule,
		GenDir:             core.DefaultGenDir,
		// The raw lock (the bytes codegen sends as GenerateProjectRequest.lock):
		// the console reads the contract pin from it, so a subset build applies
		// that contract's rules. Opaque here, as everywhere in the client.
		Lock: lockBytes,
	}
	if pbRoot := view.GetPluginPbRoot(); pbRoot != "" {
		req.StubTargets = []*codegenpb.StubTarget{{Language: "go", OutputRoot: pbRoot}}
	}
	// The ACL permission catalogue is resolved server-side from the
	// uploaded committed ACL lock proto (the client just ships the proto
	// tree — no acllock parsing client-side).
	stream, serr := cl.CompileIR(ctx)
	if serr != nil {
		return nil, fmt.Errorf("compile IR: %w", serr)
	}
	// Header first and alone, then the tree in chunks — one message cannot
	// hold it past ~95k lines of proto (see core.SendProtoChunks).
	tree := req.GetFiles()
	req.Files = nil
	if err := stream.Send(req); err != nil {
		return nil, fmt.Errorf("compile IR: %w", err)
	}
	if err := core.SendProtoChunks(tree,
		func(b []*codegenpb.ProtoFile) *codegenpb.CompileIRRequest {
			return &codegenpb.CompileIRRequest{Files: b}
		}, stream.Send); err != nil {
		return nil, fmt.Errorf("compile IR: %w", err)
	}
	resp, rerr := stream.CloseAndRecv()
	if rerr != nil {
		return nil, fmt.Errorf("compile IR: %w", rerr)
	}
	return resp.GetSchema(), nil
}
