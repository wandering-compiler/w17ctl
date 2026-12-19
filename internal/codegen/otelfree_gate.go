package codegen

import (
	"fmt"
	"go/parser"
	"go/token"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/mod/semver"
)

// Code generated for w17 0.3 links no OpenTelemetry: it reports through
// core/observx/obscore and records through lib/sysevents. Two SDK packages
// are the 0.2 setup and install OpenTelemetry into the WHOLE binary from
// their package init — core/observx (obscore plus the OTel hooks: the
// otelhttp wrapper on every REST request, the metric mirror, an in-process
// span per call) and service/bizcompanion. One hand-written import of
// either, usually for observx.ReportError, which obscore has under the same
// name, turns that on for every surface of a 0.3 binary. It compiles and
// nothing fails, so codegen refuses it, by name, with the package to use.
// Below 0.3 the generated code links observx itself and the import changes
// nothing; the gate does not apply there.

// otelInstallingImports are the SDK packages whose init installs
// OpenTelemetry, each with what a 0.3 project imports instead.
var otelInstallingImports = map[string]string{
	"github.com/wandering-compiler/sdk/go/core/observx":         "github.com/wandering-compiler/sdk/go/core/observx/obscore (the same names: ReportError, ReportEvent, …)",
	"github.com/wandering-compiler/sdk/go/service/bizcompanion": "github.com/wandering-compiler/sdk/go/service/companion",
}

// otelInstallingUses is every import of an otelInstallingImports package in
// src, as "file:line: <path> — use …".
func otelInstallingUses(name string, src []byte) []string {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.ImportsOnly)
	if err != nil {
		return nil // the compiler reports a file that does not parse
	}
	var out []string
	for _, im := range f.Imports {
		p, _ := strconv.Unquote(im.Path.Value)
		if use, bad := otelInstallingImports[p]; bad {
			out = append(out, fmt.Sprintf("%s: %s — use %s", fset.Position(im.Pos()), p, use))
		}
	}
	return out
}

// checkHandWrittenOTel refuses, for a project generating with codegen 0.3 or
// later, hand-written Go of the module at <root>/<genDir> (walkHandWrittenGo)
// that imports a package installing OpenTelemetry into the binary.
func checkHandWrittenOTel(root, genDir, codegenVersion string) error {
	if have := codegenMinor(codegenVersion); !semver.IsValid(have) || semver.Compare(have, "v0.3") < 0 {
		return nil
	}
	var bad []string
	walkHandWrittenGo(root, genDir, func(rel string, body []byte) {
		bad = append(bad, otelInstallingUses(rel, body)...)
	})
	if len(bad) == 0 {
		return nil
	}
	sort.Strings(bad)
	return fmt.Errorf("hand-written code imports a package that installs OpenTelemetry into the whole binary from its init — "+
		"code generated for w17 %s links none, and this import would turn it on for every surface (a wrapper and a span per request) "+
		"while nothing fails:\n  %s", codegenMinor(codegenVersion), strings.Join(bad, "\n  "))
}
