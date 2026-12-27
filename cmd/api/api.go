// Package api wires `w17ctl api` — publishing a partner API's contract.
//
// The lock is the console's: these commands carry the API's generated files
// and what is asked, and write back the lock the console returns. What a
// contract is, and what breaks one, the console decides.
package api

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/wandering-compiler/w17ctl/internal/core"
	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
	"github.com/wandering-compiler/sdk/go/tooling/pathguard"
)

// dir is where codegen writes partner APIs, one directory each.
const dir = "api"

// Cmd is the parent of `w17ctl api <leaf>`.
type Cmd struct {
	Publish PublishCmd `cmd:"" help:"Record a partner API's current contract (the files codegen wrote into api/<domain>/<surface>/) as published. From then on codegen refuses a change that breaks it, and writes its CHANGELOG.md. Run it again after an addition; a breaking change needs a new surface beside this one."`
	Retire  RetireCmd  `cmd:"" help:"Drop a partner API's published record, when its partners are gone: its surface can then change or be removed. The published history leaves the lock with it."`
}

// PublishCmd implements `w17ctl api publish <domain>/<surface>`.
type PublishCmd struct {
	API      string `arg:"" name:"api" help:"The partner API, as its directory under api/: <domain>/<surface>, or <domain>/<audience>.<surface> for an audience's (e.g. invoicing/partner_v1, booking/org.partner_v1)."`
	LockPath string `name:"lock" placeholder:"PATH" default:"w17/lock.yaml" help:"Path to the lock file."`
	Console  string `name:"console" placeholder:"grpcs://HOST:PORT" env:"W17_CONSOLE_ADDR" help:"gRPC endpoint of the console (owns the lock). Optional — falls back to the console you are logged in to, then the binary's compile-time default."`
}

// Run implements the command.
func (c *PublishCmd) Run() error {
	name := apiName(c.API)
	files, err := contractFiles(filepath.Dir(filepath.Dir(c.LockPath)), name)
	if err != nil {
		return fmt.Errorf("api publish: %w", err)
	}
	return core.EditLockOnDisk("api publish", c.Console, c.LockPath, &codegenpb.LockEditIntent{
		Intent: &codegenpb.LockEditIntent_PublishPartnerApi{
			PublishPartnerApi: &codegenpb.PublishPartnerApiIntent{Api: name, Files: files},
		},
	})
}

// RetireCmd implements `w17ctl api retire <domain>/<surface>`.
type RetireCmd struct {
	API      string `arg:"" name:"api" help:"The partner API, as it was published (<domain>/<surface> or <domain>/<audience>.<surface>)."`
	LockPath string `name:"lock" placeholder:"PATH" default:"w17/lock.yaml" help:"Path to the lock file."`
	Console  string `name:"console" placeholder:"grpcs://HOST:PORT" env:"W17_CONSOLE_ADDR" help:"gRPC endpoint of the console (owns the lock). Optional — falls back to the console you are logged in to, then the binary's compile-time default."`
}

// Run implements the command.
func (c *RetireCmd) Run() error {
	return core.EditLockOnDisk("api retire", c.Console, c.LockPath, &codegenpb.LockEditIntent{
		Intent: &codegenpb.LockEditIntent_RetirePartnerApi{
			RetirePartnerApi: &codegenpb.RetirePartnerApiIntent{Api: apiName(c.API)},
		},
	})
}

// apiName takes the directory for the name too, as a shell completes it. A
// domain may be called api itself: api/partner_v1 is then a name.
func apiName(arg string) string {
	name := strings.Trim(filepath.ToSlash(strings.TrimSpace(arg)), "/")
	if rest, ok := strings.CutPrefix(name, dir+"/"); ok && strings.Contains(rest, "/") {
		return rest
	}
	return name
}

// contractFile reports whether codegen writes a file of that path, in an API's
// directory, for the API's contract. Others there stay on this machine.
func contractFile(rel string) bool {
	return rel == "openapi.json" || rel == "contract.json" ||
		path.Dir(rel) == "schemas" && strings.HasSuffix(rel, ".schema.json")
}

// contractFiles reads the contract's files of an API's directory, by their
// paths in it.
func contractFiles(root, name string) ([]*codegenpb.ProtoFile, error) {
	if err := pathguard.ValidateRel(name); err != nil {
		return nil, fmt.Errorf("%q is not a partner API's name (<domain>/<surface>): %w", name, err)
	}
	base := filepath.Join(root, dir, filepath.FromSlash(name))
	var out []*codegenpb.ProtoFile
	err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(base, p)
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() || !contractFile(filepath.ToSlash(rel)) {
			return nil
		}
		body, err := os.ReadFile(p) // #nosec G304 G122 -- the project's own generated file
		if err != nil {
			return err
		}
		out = append(out, &codegenpb.ProtoFile{Filename: filepath.ToSlash(rel), Contents: body})
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) || err == nil && len(out) == 0 {
		return nil, fmt.Errorf("no contract in %s — declare the surface with a `partner` block and run `w17ctl codegen`%s", path.Join(dir, name), known(root))
	}
	return out, err
}

// known names the partner APIs the project has, for a mistyped one.
func known(root string) string {
	found, _ := filepath.Glob(filepath.Join(root, dir, "*", "*"))
	var names []string
	for _, p := range found {
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			names = append(names, filepath.Base(filepath.Dir(p))+"/"+filepath.Base(p))
		}
	}
	if len(names) == 0 {
		return ""
	}
	return " (here: " + strings.Join(names, ", ") + ")"
}
