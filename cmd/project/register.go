package project

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc/metadata"

	"github.com/wandering-compiler/w17ctl/internal/core"
	"github.com/wandering-compiler/w17ctl/internal/lockfile"
	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
	w17registrypb "github.com/wandering-compiler/sdk/go/pb/w17registry"
)

// RegisterCmd implements `w17ctl project register` — registering a project
// that ALREADY has a lock.
//
// # Why this is not `init`
//
// `init` is the wizard: it registers a project AND builds the lock from the
// answers it collects. It refuses an existing lock, and that refusal is right
// — rerunning it would rewrite connections, pinned migration targets, plugin
// activations and the generated_code declarations from defaults. Those are the
// state the lock exists to carry, and nobody can retype them accurately.
//
// So a project generating against one console had no way onto another: `init`
// refused, `project import` is the LOCAL port registry (it never touches
// project_id), and `project import-from` folds one project into another that
// already exists. Pushing was the only thing that worked, and only because the
// console used to accept a write under an id it had never registered — the
// hole this command exists to replace.
//
// # What it does
//
//	RegisterProject on the console  →  new project_id
//	EditLock(adopt_project)         →  the console re-signs the lock
//	SignAclLock, per domain         →  the console re-signs each ACL lock
//
// Exactly one field of the lock changes. The console owns the edit and the
// signature; this command ships an intent and writes back what it gets, as the
// public split requires.
//
// # The permission locks
//
// A project that comes from another console carries ACL locks that console
// signed, and this one refuses to extend an allocation it cannot verify — so
// the next codegen failed, and the only ways on were to waive the check on the
// console's own machine or to delete the locks and renumber every permission.
// Each lock therefore goes through SignAclLock unchanged: the console verifies
// it against its own keys and the keys of the consoles its operator trusts,
// and signs the same allocation with its own key. Every id is kept. A lock
// this console already signed comes back as it was.
type RegisterCmd struct {
	Name     string `name:"name" placeholder:"NAME" help:"Register under this name. Empty uses the lock's project name."`
	Org      string `name:"org" placeholder:"SLUG" help:"Organization to register under. Empty lets the console infer it when you belong to exactly one; with several, it refuses rather than guess."`
	LockPath string `name:"lock" placeholder:"PATH" default:"w17/lock.yaml" help:"Path to this project's lock. Rewritten in place with the new project_id, re-signed by the console."`
	Console  string `name:"console" placeholder:"grpcs://HOST:PORT" env:"W17_CONSOLE_ADDR" help:"Console gRPC endpoint. Falls back to the console you are logged into, then the compiled-in default."`
}

func (c *RegisterCmd) Run() error {
	addr, err := core.ResolveConsoleAddr(c.Console)
	if err != nil {
		return fmt.Errorf("project register: %w", err)
	}

	// Read the lock FIRST, so a MISSING one fails before anything is
	// registered. Registering and then failing to read would leave a project
	// on the console that no lock points at — the litter this command is
	// meant to stop producing.
	//
	// It covers the missing-lock case and only that. A registration that
	// succeeds and a subsequent lock WRITE that fails still leaves the same
	// litter, and this ordering cannot prevent it: the id being written is
	// the one the console just minted, so the write cannot come first.
	//
	// What keeps that window small rather than harmful: RegisterProject is
	// idempotent on (org, name), so re-running the command after a failed
	// write returns the SAME id and lands it — the leftover is a project
	// record the next attempt adopts, not a duplicate. Worth knowing rather
	// than worth a distributed transaction.
	lk, err := lockfile.Load(c.LockPath)
	if err != nil {
		return fmt.Errorf("project register: %w\n"+
			"  This command adopts an EXISTING lock. To create one, run `w17ctl init`.", err)
	}

	name := strings.TrimSpace(c.Name)
	if name == "" {
		name = strings.TrimSpace(lk.Project)
	}
	if name == "" {
		return fmt.Errorf("project register: no project name — the lock carries none, pass --name")
	}

	// Every call from here on acts in the organization the project is being
	// registered under — --org, or (none given) the machine default / the
	// console's inference — never in the one the lock on disk names: that lock
	// is the one being replaced, and after a console rebuild or a move to
	// another console its org_id is not one the caller has here. Read for the
	// lock edit below, it refused the edit after the registration had
	// succeeded, leaving the lock unwritten.
	core.ActInOrg(strings.TrimSpace(c.Org))
	defer core.ClearActInOrg()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cl, conn, err := core.DialProjectRegistry(addr)
	if err != nil {
		return fmt.Errorf("project register: dial %s: %w", addr, err)
	}
	defer func() { _ = conn.Close() }()

	regCtx := ctx
	if org := strings.TrimSpace(c.Org); org != "" {
		regCtx = metadata.AppendToOutgoingContext(ctx, "w17-org", org)
	}
	resp, err := cl.RegisterProject(regCtx, &w17registrypb.RegisterProjectRequest{Name: name})
	if err != nil {
		return fmt.Errorf("project register: %w", err)
	}
	projectID := resp.GetProjectId()
	if projectID == "" {
		return fmt.Errorf("project register: console returned an empty project_id")
	}

	prior := lk.ProjectID
	if err := core.EditLockOnDisk("project register", addr, c.LockPath, &codegenpb.LockEditIntent{
		Intent: &codegenpb.LockEditIntent_AdoptProject{
			AdoptProject: &codegenpb.AdoptProjectIntent{
				ProjectId: projectID,
				Project:   name,
				W17Url:    addr,
			},
		},
	}); err != nil {
		return err
	}

	resigned, err := resignACLLocks(addr, c.LockPath)
	if err != nil {
		return fmt.Errorf("project register: %w\n"+
			"  The project is registered and its lock rewritten; re-run this command once the console can verify the permission locks.", err)
	}

	fmt.Printf("✓ registered %q on %s\n", name, addr)
	fmt.Printf("  project_id: %s\n", projectID)
	if prior != "" && prior != projectID {
		// Said plainly, because the consequence is not obvious: anything the
		// console holds under the OLD id stays there and stays unreachable.
		// The id is minted by the console, so the previous one cannot be
		// re-claimed — a first push under the new id is the way forward.
		fmt.Printf("  was:        %s (anything stored under it stays there; push again under the new id)\n", prior)
	}
	for _, rel := range resigned {
		fmt.Printf("  re-signed:  %s\n", rel)
	}
	return nil
}

// aclLockGlob finds every domain's permission lock under the project's proto
// directory (the lock's generated_code.proto_dir, `proto` when it names none).
const aclLockGlob = "domains/*/w17.lock.acl.proto"

// resignACLLocks has the console sign every domain's ACL lock again, with the
// allocation unchanged, and writes each back. The project root is the
// directory above the lock's `w17/`; the locks sit under the proto directory
// the lock names, as codegen reads them. It returns the paths it rewrote.
//
// All locks are signed before any is written, so a refusal leaves every file
// as it was.
func resignACLLocks(addr, lockPath string) ([]string, error) {
	root := filepath.Dir(filepath.Dir(lockPath))
	lockBytes, err := os.ReadFile(lockPath)
	if err != nil {
		return nil, fmt.Errorf("read lock %s: %w", lockPath, err)
	}
	cl, conn, err := core.DialCodegen(addr)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", addr, err)
	}
	defer func() { _ = conn.Close() }()
	// Where the locks are is the lock's to say. Guessing `proto` re-signed
	// nothing in a project whose protos live elsewhere, and said nothing
	// either — the next codegen then refused the lock as tampered.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	view, err := cl.DescribeLock(ctx, &codegenpb.DescribeLockRequest{Lock: lockBytes})
	cancel()
	if err != nil {
		return nil, fmt.Errorf("the console did not read the lock, so where the permission locks are is unknown: %w", err)
	}
	protoDir := view.GetProtoDir()
	if protoDir == "" {
		protoDir = "proto"
	}
	paths, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(protoDir), filepath.FromSlash(aclLockGlob)))
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, nil
	}
	sort.Strings(paths)
	placer := core.PlacerFn(conn)

	signed := make([][]byte, len(paths))
	for i, p := range paths {
		prior, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		domain := filepath.Base(filepath.Dir(p))
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		resp, err := placer.SignAclLock(ctx, &codegenpb.SignAclLockRequest{
			Lock: lockBytes, Domain: domain, Prior: prior, Unsigned: withoutACLSignature(prior),
		})
		cancel()
		if err != nil {
			return nil, fmt.Errorf("the console did not sign the permission lock of domain %q: %w", domain, err)
		}
		signed[i] = resp.GetSigned()
	}
	var rewritten []string
	for i, p := range paths {
		prior, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		if bytes.Equal(prior, signed[i]) {
			continue
		}
		if err := lockfile.WriteAtomic(p, signed[i], 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", p, err)
		}
		rel, _ := filepath.Rel(root, p)
		rewritten = append(rewritten, filepath.ToSlash(rel))
	}
	return rewritten, nil
}

// withoutACLSignature drops the signature line from a rendered ACL lock —
// the unsigned form SignAclLock stamps a new signature into.
func withoutACLSignature(lock []byte) []byte {
	var out bytes.Buffer
	for _, l := range bytes.SplitAfter(lock, []byte("\n")) {
		if bytes.HasPrefix(l, []byte("option (w17.lock_signature) = ")) {
			continue
		}
		out.Write(l)
	}
	return out.Bytes()
}
