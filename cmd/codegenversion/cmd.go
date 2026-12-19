// Package codegenversion wires `w17ctl codegen-version` — the lock's
// `codegen_version`, the codegen engine the project generates with.
package codegenversion

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/mod/semver"

	"github.com/wandering-compiler/w17ctl/internal/core"
	"github.com/wandering-compiler/w17ctl/internal/sdkupdate"
	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
)

// Cmd implements `w17ctl codegen-version <version>`.
//
// Like `sdk pin` it ships a LockEditIntent and writes back what the console
// returns: the lock is signed, and the pin's shape is checked server-side.
// `w17ctl update --all` sets it for you, to the minor of the SDK it pins; this
// is for the other two cases — an exact release candidate, and going back.
type Cmd struct {
	Version  string `arg:"" optional:"" name:"version" help:"A release minor (v0.1) — the project then gets that minor's newest patch — or an exact release candidate (v0.2.0-rc.3), which the console serves only to a project opted in on its page in the console (Codegen). Omit it with --clear."`
	Clear    bool   `name:"clear" help:"Remove the pin. A lock without one generates with v0.1, whatever newer minor the console carries, so the SDK pin moves back to v0.1 like a move to v0.1 does; a new project is always given a pin."`
	LockPath string `name:"lock" placeholder:"PATH" default:"w17/lock.yaml" help:"Path to the lock file."`
	Console  string `name:"console" placeholder:"grpcs://HOST:PORT" env:"W17_CONSOLE_ADDR" help:"gRPC endpoint of the console (owns the lock). Optional — falls back to the console you are logged in to, then the binary's compile-time default."`
}

func (c *Cmd) Run() error {
	switch {
	case c.Clear && c.Version != "":
		return fmt.Errorf("codegen-version: pass a version or --clear, not both")
	case !c.Clear && c.Version == "":
		return fmt.Errorf("codegen-version: name a version (v0.1, or v0.2.0-rc.3) — or --clear to remove the pin")
	}
	before, _ := os.ReadFile(c.LockPath) // only for the age-path note below
	// The SDK pin before the move: the console moves a pin of another line
	// with the codegen version (to that line's floor, or clears it), so the
	// lock after the edit no longer says what the project was on.
	sdkBefore := ""
	if lockAbs, err := filepath.Abs(c.LockPath); err == nil {
		sdkBefore = sdkupdate.LockedVersion(filepath.Dir(filepath.Dir(lockAbs)))
	}
	if err := core.EditLockOnDisk("codegen-version", c.Console, c.LockPath, &codegenpb.LockEditIntent{
		Intent: &codegenpb.LockEditIntent_SetCodegenVersion{
			SetCodegenVersion: &codegenpb.SetCodegenVersionIntent{Version: c.Version},
		},
	}); err != nil {
		return err
	}
	if c.Clear {
		// A lock without a pin generates with v0.1, whatever newer minor the
		// console carries — so clearing is a move to v0.1, and the SDK pin
		// follows it like any other.
		fmt.Fprintf(core.Stdout, "codegen-version: cleared — a lock without a pin generates with %s (lock re-signed)\n", noPinMinor)
		return c.followSdk(noPinMinor, sdkBefore)
	}
	fmt.Fprintf(core.Stdout, "codegen-version: %s (lock re-signed — the next codegen generates with it)\n", c.Version)
	if retiresAgePath(before, c.Version) {
		fmt.Fprintf(core.Stdout, "codegen-version: the lock's age secrets path (secrets.mode / secrets.age_recipients) is retired from %s and was dropped — "+
			"secret values come only from the console: `w17ctl secrets set --env <env> <service> KEY`, fetched at deploy by `w17ctl secrets fetch`. "+
			"A .secrets.age the project still ships is read by 0.3 runtimes with a warning, and not from 0.4: move its values to the console, then delete it and its key\n", c.Version)
	}
	return c.followSdk(c.Version, sdkBefore)
}

// noPinMinor is what a lock without codegen_version generates with (the
// guide topic cli.codegen-versions); the console holds the same rule.
const noPinMinor = "v0.1"

// ageFormatSince is the first codegen minor whose lock (format v2) has no age
// secrets path — the console's own constant for it, which the console applies
// when it signs the move (retiring the age secrets).
const ageFormatSince = "v0.3"

// retiresAgePath reports whether moving a lock whose bytes were `before` to
// version v drops an age recipient it recorded, so the command can say so:
// the console drops it silently, as part of the format change.
func retiresAgePath(before []byte, v string) bool {
	if !semver.IsValid(v) || semver.Compare(semver.MajorMinor(v), ageFormatSince) < 0 {
		return false
	}
	return bytes.Contains(before, []byte("age_recipients:")) && bytes.Contains(before, []byte("- age1"))
}

// followSdk keeps the lock's SDK pin on the codegen minor: the code a minor's
// engine writes builds against that minor's SDK, in both directions. Back
// (v0.2 → v0.1), the engine's code may not build against a newer SDK; forward,
// the SDK floor refuses the codegen until the SDK moves. Either way the pin
// moves to that minor's newest release, and nothing else would move it.
// cur is the SDK pin before the move. The console has already moved a pin of
// another line to the new line's floor, or cleared it when it knows none; the
// pin then goes to the line's newest release here.
func (c *Cmd) followSdk(v, cur string) error {
	if !semver.IsValid(v) || semver.MajorMinor(v) != v {
		return nil // an exact release candidate is pinned by hand, SDK included
	}
	if !semver.IsValid(cur) {
		// Nothing to move, and nothing that says which SDK the project
		// builds on: codegen falls back to the modules or the proxy. Said, so
		// the pair is not left to chance.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if target, err := latestOnMinor(ctx, v); err == nil {
			fmt.Fprintf(core.Stdout, "codegen-version: the lock pins no SDK — `w17ctl sdk pin %s` pins the newest %s release, which the %s engine's code builds on\n", target, v, v)
		} else {
			fmt.Fprintf(core.Stdout, "codegen-version: the lock pins no SDK — `w17ctl sdk pin <a %s release>` pins one the %s engine's code builds on\n", v, v)
		}
		return nil
	}
	cmp := semver.Compare(semver.MajorMinor(cur), v)
	if cmp == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	target, err := latestOnMinor(ctx, v)
	if cmp < 0 {
		// Forward: the lock's SDK pin moves with the codegen (codegen writes
		// every generated go.mod from it); the hand-written modules move
		// with `sdk update`.
		if err != nil {
			fmt.Fprintf(core.Stdout, "codegen-version: the project's SDK pin was %s, which is not on %s, and no %s release of the SDK is published yet — `w17ctl sdk pin <a %s version>` and `w17ctl sdk update --version <it>` move it\n", cur, v, v, v)
			return nil
		}
		if err := pinSdkVia(c.Console, c.LockPath, target); err != nil {
			return fmt.Errorf("codegen-version: %s is pinned, but moving the SDK pin %s to %s failed: %w", v, cur, target, err)
		}
		fmt.Fprintf(core.Stdout, "codegen-version: SDK pin %s → %s, the newest %s release; `w17ctl sdk update --version %s` moves the hand-written modules too\n", cur, target, v, target)
		return nil
	}
	if err != nil {
		return fmt.Errorf("codegen-version: %s is pinned, but the SDK pin %s is newer than %s and could not be moved back: %w — `w17ctl sdk pin <a %s release>`", v, cur, v, err, v)
	}
	if err := pinSdkVia(c.Console, c.LockPath, target); err != nil {
		return fmt.Errorf("codegen-version: %s is pinned, but moving the SDK pin %s back to %s failed: %w", v, cur, target, err)
	}
	fmt.Fprintf(core.Stdout, "codegen-version: SDK pin %s → %s, the newest %s release (the next codegen writes it into every go.mod)\n", cur, target, v)
	return nil
}

// latestOnMinor is a seam for tests.
var latestOnMinor = sdkupdate.LatestOnMinor

// pinSdkVia sets the lock's sdk_version through the console, which re-signs it.
func pinSdkVia(console, lockPath, version string) error {
	return core.EditLockOnDisk("codegen-version", console, lockPath, &codegenpb.LockEditIntent{
		Intent: &codegenpb.LockEditIntent_SetSdkVersion{SetSdkVersion: &codegenpb.SetSdkVersionIntent{Version: version}},
	})
}

// pinSdk is pinSdkVia on the default console (tests).
func pinSdk(lockPath, version string) error { return pinSdkVia("", lockPath, version) }
