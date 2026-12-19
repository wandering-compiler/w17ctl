package codegen

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"google.golang.org/protobuf/proto"

	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
)

// "Nothing changed, no run": a codegen whose inputs, engine and client are
// those of the last run, in a checkout that still holds exactly what that run
// left, would write the same bytes again. The client then calls no worker. The decision is the
// client's alone and needs nothing of the engine but its exact version: the
// same inputs on the same released engine give the same output.
//
// The record of that run lives in the written-files record
// (w17/.codegen-manifest.json, gitignored), beside the digests it is checked
// against. Any run rewrites the record without it (recordWrittenManifest), so
// only a run that finished leaves one.

// runDigestVersion changes when what goes into the digest changes, so a
// record an older client wrote never matches.
const runDigestVersion = "codegen-run/1"

// lastRun is what the last successful run was computed from and what it left.
type lastRun struct {
	// Inputs is runKey of the run.
	Inputs string `json:"inputs"`
	// Outputs are the project-root-relative paths the run wrote; each must
	// still hold the digest writtenManifest.Files records for it.
	Outputs []string `json:"outputs"`
	// Scaffolds are the generate-if-missing files the run asked for; each
	// must still exist (its content is the author's).
	Scaffolds []string `json:"scaffolds,omitempty"`
	// External are outputs outside the project root — the workflows of a
	// project in a directory of its repository — by their path relative to
	// the root, with the digest the run left there.
	External map[string]string `json:"external,omitempty"`
	// Warnings are the advisories the run printed. They describe the inputs,
	// which have not changed, so a skipped run prints them again.
	Warnings []string `json:"warnings,omitempty"`
}

// runInputs is what Run gathers from the checkout for one run.
type runInputs struct {
	lock            []byte
	header          *codegenpb.GenerateProjectRequest
	files, genFiles []*codegenpb.ProtoFile
	genWarnings     []string
	infra           []byte
	w17Path         string
}

// runKeyInputs is everything a run's output is computed from: what the
// client sends, and what decides how it writes the answer.
type runKeyInputs struct {
	engine     string // LockView.engine_version: exact, never "dev"
	client     string // this binary's version
	gofmt      string
	sdkVersion string
	lock       []byte
	header     *codegenpb.GenerateProjectRequest
	files      []*codegenpb.ProtoFile
	genFiles   []*codegenpb.ProtoFile
}

// keyable says whether a run has a key at all. It has none when the engine
// has no exact version (a dev console, an older console that does not say),
// when this client has none (a local build, whose code changes without its
// version), or when co-developing against local SDK and compiler checkouts
// (their contents are no input the client hashes). Such a run always runs and
// records nothing.
func keyable(engine, client, w17Path string) bool {
	return engine != "" && client != "" && w17Path == ""
}

// runKey is the digest of a run's inputs. Every part is length-prefixed, so
// no two different input sets hash the same stream, and each proto message
// is marshalled deterministically.
func runKey(in runKeyInputs) (string, error) {
	h := sha256.New()
	put := func(b []byte) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(b)))
		h.Write(n[:])
		h.Write(b)
	}
	det := proto.MarshalOptions{Deterministic: true}
	putMsg := func(m proto.Message) error {
		b, err := det.Marshal(m)
		if err != nil {
			return err
		}
		put(b)
		return nil
	}
	for _, s := range []string{runDigestVersion, in.engine, in.client, in.gofmt, in.sdkVersion} {
		put([]byte(s))
	}
	put(in.lock)
	if err := putMsg(in.header); err != nil {
		return "", err
	}
	for _, set := range [][]*codegenpb.ProtoFile{in.files, in.genFiles} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(set)))
		put(n[:])
		for _, f := range set {
			if err := putMsg(f); err != nil {
				return "", err
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// upToDate reports whether the last run was computed from key and the
// checkout still holds what it left, and returns its warnings. Any doubt — no
// record, a damaged one, a file missing or changed — is "no".
func upToDate(root, key string) (bool, []string) {
	m, err := loadWrittenManifest(root)
	if err != nil || m == nil || m.LastRun == nil || m.LastRun.Inputs != key {
		return false, nil
	}
	r := m.LastRun
	for _, rel := range r.Outputs {
		want, ok := m.Files[rel]
		if !ok {
			return false, nil
		}
		target, err := containedJoin(root, rel)
		if err != nil {
			return false, nil
		}
		if got, err := fileDigest(target); err != nil || got != want {
			return false, nil
		}
	}
	for _, rel := range r.Scaffolds {
		target, err := containedJoin(root, rel)
		if err != nil {
			return false, nil
		}
		if _, err := os.Lstat(target); err != nil {
			return false, nil
		}
	}
	for rel, want := range r.External {
		if got, err := fileDigest(filepath.Join(root, filepath.FromSlash(rel))); err != nil || got != want {
			return false, nil
		}
	}
	return true, r.Warnings
}

// recordLastRun adds the finished run to the written-files record, which
// recordWrittenManifest has just rewritten from the same writes. A record that
// cannot be read or written leaves the next run to run — never to skip.
func recordLastRun(root, key string, writes []*codegenpb.GeneratedFile, external []string, warnings []string, stdout io.Writer) {
	m, err := loadWrittenManifest(root)
	if err != nil || m == nil {
		return
	}
	r := &lastRun{Inputs: key, Warnings: warnings}
	for _, f := range writes {
		rel := filepath.ToSlash(f.GetRelativePath())
		if f.GetIfMissing() {
			r.Scaffolds = append(r.Scaffolds, rel)
			continue
		}
		if _, ok := m.Files[rel]; !ok {
			// Not recorded (unreadable after the write): this run cannot be
			// vouched for.
			return
		}
		r.Outputs = append(r.Outputs, rel)
	}
	for _, abs := range external {
		rel, err := filepath.Rel(root, abs)
		if err != nil {
			return
		}
		d, err := fileDigest(abs)
		if err != nil {
			return
		}
		if r.External == nil {
			r.External = map[string]string{}
		}
		r.External[filepath.ToSlash(rel)] = d
	}
	sort.Strings(r.Outputs)
	sort.Strings(r.Scaffolds)
	m.LastRun = r
	p := filepath.Join(root, filepath.FromSlash(writtenManifestRel))
	if err := writeManifestFile(p, *m); err != nil {
		fmt.Fprintf(stdout, "warning: could not record this run (%v); the next codegen runs even if nothing changes\n", err)
	}
}
