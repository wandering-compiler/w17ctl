// Package releasegate is the client half of the deploy's compat gate
// (decision environments-as-tiers-on-shared-servers §4; the console's
// deploy.ReleaseGate): a deploy compiles the schema it is about to put live,
// asks the console whether the environment may take it (Check), and once it is
// live records it (Record). Until the project's first release into a prod
// environment every deploy is free; after it, a change BREAKING against what
// the environment runs is refused — a dev environment may take one on purpose
// (--allow-breaking), prod never.
//
// `w17ctl env gate|record` and `w17ctl deploy` use it; the generated deploy
// workflow runs the two commands.
package releasegate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wandering-compiler/w17ctl/internal/core"
	"github.com/wandering-compiler/w17ctl/internal/lockfile"
	"github.com/wandering-compiler/w17ctl/internal/schema"
	"github.com/wandering-compiler/w17ctl/internal/storageclient"
	deploypb "github.com/wandering-compiler/sdk/go/pb/consoleapi/deploy"
)

// LoadIR is the seam the tests replace: the project's compiled schema, with
// descriptors (the compat engine's API and wire domains need them).
var LoadIR = func(ctx context.Context, root, console string) ([]byte, error) {
	protos, err := projectProtos(root)
	if err != nil || len(protos) == 0 {
		return nil, err
	}
	return schema.LoadIRBytesWithDescriptors(ctx, protos, nil, console)
}

// Request names what is deployed where.
type Request struct {
	Console       string
	Project       string
	Environment   string
	Commit        string
	AllowBreaking bool
	// Root is the project's root; empty = found from the working directory.
	Root string
}

// Check asks the gate. A refusal is the console's error, returned as is; a
// console that does not serve the gate yet is said once and passes.
func Check(r Request) error {
	sc, ir, err := r.begin()
	if err != nil || sc == nil {
		return err
	}
	defer sc.Close()
	ctx, cancel := core.ClientCtx()
	defer cancel()
	resp, err := sc.RG.Check(ctx, &deploypb.ReleaseCheckReq{
		ProjectId: r.Project, Environment: r.Environment, IrSchema: ir, Commit: r.Commit, AllowBreaking: r.AllowBreaking,
	})
	if unserved(err) {
		fmt.Fprintf(core.Stdout, "release gate: the console does not check deploys yet (it serves no ReleaseGate) — %s is deployed unchecked\n", r.Environment)
		return nil
	}
	if err != nil {
		return fmt.Errorf("release gate: %w", err)
	}
	switch resp.GetVerdict() {
	case deploypb.ReleaseCheckResp_FREE:
		fmt.Fprintf(core.Stdout, "release gate: %s — the project is not live yet (no prod release), so the schema may change freely\n", r.Environment)
	case deploypb.ReleaseCheckResp_ALLOWED_BREAKING:
		fmt.Fprintf(core.Stdout, "release gate: %s — BREAKING against %s (%s), deployed anyway (--allow-breaking):\n", r.Environment, resp.GetBaselineEnvironment(), shortCommit(resp.GetBaselineCommit()))
	default:
		fmt.Fprintf(core.Stdout, "release gate: %s — compatible with what %s runs (%s)\n", r.Environment, resp.GetBaselineEnvironment(), shortCommit(resp.GetBaselineCommit()))
	}
	for _, f := range resp.GetFindings() {
		fmt.Fprintf(core.Stdout, "  %s\n", f)
	}
	return nil
}

// Record reports the schema live in the environment.
func Record(r Request) error {
	sc, ir, err := r.begin()
	if err != nil || sc == nil {
		return err
	}
	defer sc.Close()
	ctx, cancel := core.ClientCtx()
	defer cancel()
	resp, err := sc.RG.Record(ctx, &deploypb.ReleaseRecordReq{ProjectId: r.Project, Environment: r.Environment, IrSchema: ir, Commit: r.Commit})
	if unserved(err) {
		fmt.Fprintf(core.Stdout, "release gate: the console records no releases yet (it serves no ReleaseGate)\n")
		return nil
	}
	if err != nil {
		return fmt.Errorf("release record: %w", err)
	}
	if resp.GetLive() {
		fmt.Fprintf(core.Stdout, "release recorded: %s — the project's first prod release: from now on every deploy must stay compatible with what its environment runs\n", r.Environment)
	} else {
		fmt.Fprintf(core.Stdout, "release recorded: %s\n", r.Environment)
	}
	return nil
}

func (r *Request) begin() (*storageclient.StorageClients, []byte, error) {
	if r.Environment == "" {
		return nil, nil, fmt.Errorf("release gate: name the environment")
	}
	if r.Root == "" {
		root, err := core.FindProjectRoot()
		if err != nil {
			return nil, nil, fmt.Errorf("release gate: not inside a w17 project: %w", err)
		}
		r.Root = root
	}
	project, err := storageclient.ResolveProjectID(r.Project)
	if err != nil {
		return nil, nil, err
	}
	r.Project = project
	ctx, cancel := core.ClientCtx()
	defer cancel()
	ir, err := LoadIR(ctx, r.Root, r.Console)
	if err != nil {
		return nil, nil, fmt.Errorf("release gate: compile the schema: %w", err)
	}
	if len(ir) == 0 {
		// A project of websites alone: no proto tree, no schema to keep compatible.
		fmt.Fprintf(core.Stdout, "release gate: %s — the project has no proto tree, so no schema to check\n", r.Environment)
		return nil, nil, nil
	}
	sc, err := storageclient.DialStorageFn(r.Console)
	if err != nil {
		return nil, nil, err
	}
	return sc, ir, nil
}

func unserved(err error) bool { return status.Code(err) == codes.Unimplemented }

func shortCommit(c string) string {
	switch {
	case c == "":
		return "an unnamed commit"
	case len(c) > 12:
		return c[:12]
	}
	return c
}

// projectProtos is every .proto under the project's proto root — the tree
// codegen compiles (migrate generate discovers the same).
func projectProtos(root string) ([]string, error) {
	protoDir := "proto"
	if lk, err := lockfile.Load(filepath.Join(root, "w17", "lock.yaml")); err == nil {
		if d := strings.Trim(lk.GeneratedCode.ProtoDir, "/"); d != "" {
			protoDir = d
		}
	}
	var out []string
	if _, err := os.Stat(filepath.Join(root, protoDir)); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	err := filepath.WalkDir(filepath.Join(root, protoDir), func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if !d.IsDir() && strings.HasSuffix(path, ".proto") {
			out = append(out, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk %s: %w", protoDir, err)
	}
	sort.Strings(out)
	return out, nil
}
