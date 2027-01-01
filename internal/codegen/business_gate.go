package codegen

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/mod/semver"

	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
)

// The 0.3 business bundle calls the project's RegisterBusiness with the
// boot's context first. A package still written for 0.2 fails only when the
// image is built, as a Go type error inside generated code. The console
// cannot say it earlier: what it receives of hand-written Go is a projection
// without functions (readGenGoFiles). So the signature is read here, where
// the source is.

// oldRegisterBusiness is where src declares RegisterBusiness with the 0.2
// signature's three parameters, as "file:line"; "" when it does not. Any
// other count is the Go compiler's to judge.
func oldRegisterBusiness(name string, src []byte) string {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	if err != nil {
		return "" // the compiler reports a file that does not parse
	}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Name.Name != "RegisterBusiness" {
			continue
		}
		if fn.Type.Params.NumFields() == 3 {
			pos := fset.Position(fn.Pos())
			return fmt.Sprintf("%s:%d", pos.Filename, pos.Line)
		}
	}
	return ""
}

// checkRegisterBusiness refuses, for a project generating with codegen 0.3
// or later, a Go business tier whose register package still has the 0.2
// RegisterBusiness. A lock names that package by its project-relative
// directory, or the 0.2 way, relative to the Go module at <root>/<genDir>.
func checkRegisterBusiness(root, genDir, codegenVersion string, bundles []*codegenpb.LockBusinessBundle) error {
	if have := codegenMinor(codegenVersion); !semver.IsValid(have) || semver.Compare(have, "v0.3") < 0 {
		return nil
	}
	gen := strings.Trim(filepath.ToSlash(genDir), "/")
	dirs := map[string]bool{}
	for _, b := range bundles {
		reg := strings.Trim(b.GetRegister(), "/")
		if reg == "" || (b.GetLanguage() != "" && b.GetLanguage() != "go") {
			continue
		}
		if !strings.HasPrefix(reg, gen+"/") {
			reg = path.Join(gen, reg)
		}
		dirs[reg] = true
	}
	if len(dirs) == 0 {
		return nil
	}
	var bad []string
	walkHandWrittenGo(root, genDir, func(rel string, body []byte) {
		if !dirs[path.Dir(rel)] {
			return
		}
		if at := oldRegisterBusiness(rel, body); at != "" {
			bad = append(bad, at)
		}
	})
	if len(bad) == 0 {
		return nil
	}
	sort.Strings(bad)
	return fmt.Errorf("RegisterBusiness has the 0.2 signature — from codegen v0.3 the business tier calls it with the boot's context first:\n"+
		"  func RegisterBusiness(ctx context.Context, cfg *<pkg>.EnvConfig, registry <pkg>.HandlerRegistry, clients <pkg>.ClientSet) error\n"+
		"  fix: add `ctx context.Context` as the first parameter (import \"context\") in:\n  %s", strings.Join(bad, "\n  "))
}
