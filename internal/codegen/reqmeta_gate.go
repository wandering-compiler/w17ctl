package codegen

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/mod/semver"
)

// Request metadata is not raw gRPC metadata inside a w17 process: the SDK
// keeps it as one typed, immutable value, writes the wire's metadata
// itself, and an in-process context carries no metadata.MD at all. A
// hand-written handler reading grpc-go's incoming metadata therefore reads
// nothing, and one writing grpc-go's outgoing metadata sends nothing — the
// SDK's serializer replaces it (and must: an unvalidated key never crosses
// a hop). The code compiles and silently does the wrong thing, so codegen
// refuses it, by name, with the typed call to use instead.

// rawRequestMetadataCalls are grpc-go's context metadata calls, each with
// the SDK call that replaces it. Response metadata (grpc.SetHeader,
// SetTrailer, metadata.Pairs, metadata.MD itself) is not request metadata
// and stays allowed.
var rawRequestMetadataCalls = map[string]string{
	"FromIncomingContext":      "reqmeta.From(ctx) — typed getters (Principal, Scope, Language, Header(key), Custom(key), …)",
	"ValueFromIncomingContext": "reqmeta.From(ctx).Header(key) or .Custom(key)",
	"NewIncomingContext":       "principal.Without / principal.ActAs (the SDK replaces the caller's principal; nothing else may)",
	"AppendToOutgoingContext":  "reqmeta.WithCustom(ctx, key, vals...) (a credential for another surface's gateway: reqmeta.WithCredential)",
	"NewOutgoingContext":       "reqmeta.WithCustom / reqmeta.RelayCustom",
	"FromOutgoingContext":      "the custom values you set are yours: keep them, or read the caller's through reqmeta.From(ctx)",
}

// rawRequestMetadataUses is every use of a raw request-metadata call in
// src, as "file:line: metadata.Call — use …".
func rawRequestMetadataUses(name string, src []byte) []string {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil // the compiler reports a file that does not parse
	}
	alias := ""
	for _, im := range f.Imports {
		if p, _ := strconv.Unquote(im.Path.Value); p == "google.golang.org/grpc/metadata" {
			alias = "metadata"
			if im.Name != nil {
				alias = im.Name.Name
			}
		}
	}
	if alias == "" || alias == "_" {
		return nil
	}
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok || id.Name != alias {
			return true
		}
		if use, bad := rawRequestMetadataCalls[sel.Sel.Name]; bad {
			out = append(out, fmt.Sprintf("%s: metadata.%s — use %s", fset.Position(sel.Pos()), sel.Sel.Name, use))
		}
		return true
	})
	return out
}

// checkHandWrittenRequestMetadata refuses hand-written Go of the module at
// <root>/<genDir> (tests, the generated tree, vendor/, testdata/ and dot
// directories excluded — the files readGenGoFiles projects) that reads or
// writes request metadata through grpc-go's metadata API, on a project whose
// SDK keeps request metadata typed (typedRequestMetadata). The files are
// read here and never leave this machine.
func checkHandWrittenRequestMetadata(root, genDir, codegenVersion string) error {
	if !typedRequestMetadata(codegenVersion) {
		return nil
	}
	var bad []string
	walkHandWrittenGo(root, genDir, func(rel string, body []byte) {
		bad = append(bad, rawRequestMetadataUses(rel, body)...)
	})
	if len(bad) == 0 {
		return nil
	}
	sort.Strings(bad)
	return fmt.Errorf("hand-written code reads or writes request metadata through grpc-go's metadata API, which a w17 process does not carry "+
		"(incoming reads see nothing, outgoing writes are never sent) — use the SDK's typed request metadata, "+
		"github.com/wandering-compiler/sdk/go/lib/reqmeta:\n  %s", strings.Join(bad, "\n  "))
}

// walkHandWrittenGo calls visit with every hand-written Go file of the
// module at <root>/<genDir> — tests, the generated tree, vendor/, testdata/,
// node_modules/ and dot directories excluded (the files readGenGoFiles
// projects) — its project-root-relative slash path and its bytes. The files
// are read here and never leave this machine.
func walkHandWrittenGo(root, genDir string, visit func(rel string, body []byte)) {
	base := filepath.Join(root, genDir)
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
			rel = path
		}
		visit(filepath.ToSlash(rel), body)
		return nil
	})
}

// typedRequestMetadata is whether a project pinned at codegenVersion
// generates for an SDK that keeps request metadata typed: the 0.3 line from
// v0.3.0-rc.3 on, and every later line. A project on v0.1 or v0.2, or on an
// earlier 0.3 candidate, builds against an SDK release where grpc-go's
// metadata API still carries request metadata, and keeps working as it was
// released: refusing it would stop a released project's codegen for code
// that runs correctly on its own SDK.
func typedRequestMetadata(codegenVersion string) bool {
	minor := codegenMinor(codegenVersion)
	if !semver.IsValid(minor) || semver.Compare(minor, "v0.3") < 0 {
		return false
	}
	if semver.Compare(minor, "v0.3") > 0 {
		return true
	}
	v := codegenVersion
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	if semver.IsValid(v) && semver.Prerelease(v) != "" {
		return semver.Compare(v, "v0.3.0-rc.3") >= 0
	}
	return true
}
