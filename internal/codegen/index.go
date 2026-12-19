package codegen

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"google.golang.org/protobuf/proto"

	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
)

// The dependency index. The engine builds it and sends it as a run's last op;
// the client keeps it in w17/tmp/codegen-index.pb and compares the next run's
// inputs with it. Only set arithmetic happens here: the rules are the
// engine's. It is an optimization only, so every doubt is "no index".

// indexRel is where the index lives, under the project root; w17/tmp/ is
// ignored by git.
const indexRel = "w17/tmp/codegen-index.pb"

// knownIndexFormat is the CodegenIndex.format this client reads.
const knownIndexFormat = 1

func lockHash(lock []byte) []byte {
	h := sha256.Sum256(lock)
	return h[:16]
}

func inputHash(b []byte) []byte {
	h := sha256.Sum256(b)
	return h[:16]
}

// indexInputs are a run's inputs by the names the index gives them: a proto
// by its path, a hand-written Go file as "go:" and its path, the infra file as
// "infra.yaml" — what the engine names them by.
func indexInputs(in *runInputs) map[string][]byte {
	out := map[string][]byte{}
	for _, f := range in.files {
		out[f.GetFilename()] = f.GetContents()
	}
	for _, f := range in.genFiles {
		out["go:"+f.GetFilename()] = f.GetContents()
	}
	if len(in.infra) > 0 {
		out["infra.yaml"] = in.infra
	}
	return out
}

// indexPaths are the index's path nodes as paths.
func indexPaths(idx *codegenpb.CodegenIndex) ([]string, bool) {
	nodes := idx.GetPaths()
	out := make([]string, len(nodes))
	for i := 1; i < len(nodes); i++ {
		p := nodes[i].GetParent()
		if int(p) >= i { // parents come first; anything else is damage
			return nil, false
		}
		if p == 0 {
			out[i] = nodes[i].GetName()
		} else {
			out[i] = out[p] + "/" + nodes[i].GetName()
		}
	}
	return out, true
}

// undelta is the inverse of the engine's delta coding.
func undelta(ds []uint32) []uint32 {
	out := make([]uint32, len(ds))
	var prev uint32
	for i, d := range ds {
		prev += d
		out[i] = prev
	}
	return out
}

// loadIndex reads the index, or nil when there is none this run can use: none
// on disk, damaged, of another format, or of another engine or lock.
func loadIndex(root, engine string, lock []byte) *codegenpb.CodegenIndex {
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(indexRel)))
	if err != nil {
		return nil
	}
	idx := &codegenpb.CodegenIndex{}
	if proto.Unmarshal(b, idx) != nil || idx.GetFormat() != knownIndexFormat ||
		engine == "" || idx.GetEngine() != engine || string(idx.GetLockHash()) != string(lockHash(lock)) {
		return nil
	}
	return idx
}

// dirtyAreas are the areas whose inputs changed between the index and in,
// sorted, and whether the index can answer at all: an input added or removed
// is a change no area's list can show, so it cannot.
func dirtyAreas(idx *codegenpb.CodegenIndex, in *runInputs) ([]string, bool) {
	paths, ok := indexPaths(idx)
	if !ok {
		return nil, false
	}
	now := indexInputs(in)
	if len(now) != len(idx.GetInputs()) {
		return nil, false
	}
	changed := map[uint32]bool{}
	for i, input := range idx.GetInputs() {
		if int(input.GetPath()) >= len(paths) {
			return nil, false
		}
		b, ok := now[paths[input.GetPath()]]
		if !ok {
			return nil, false
		}
		if string(inputHash(b)) != string(input.GetHash()) {
			changed[uint32(i)] = true
		}
	}
	var out []string
	for _, a := range idx.GetAreas() {
		for _, id := range undelta(a.GetInputs()) {
			if changed[id] {
				out = append(out, a.GetId())
				break
			}
		}
	}
	sort.Strings(out)
	return out, true
}

// recordIndex keeps the run's index for the next run, with the input hashes as
// the run left them: an input the run rewrote (a lock proto) counts as what
// the next run reads. A failure leaves no index, which only costs the next
// run its comparison.
func recordIndex(root, engine string, lock []byte, idx *codegenpb.CodegenIndex, after *runInputs, stdout io.Writer) {
	p := filepath.Join(root, filepath.FromSlash(indexRel))
	if idx == nil || engine == "" || after == nil {
		_ = os.Remove(p)
		return
	}
	idx = proto.Clone(idx).(*codegenpb.CodegenIndex)
	idx.Engine = engine
	idx.LockHash = lockHash(lock)
	if paths, ok := indexPaths(idx); ok {
		now := indexInputs(after)
		for _, input := range idx.GetInputs() {
			if int(input.GetPath()) < len(paths) {
				if b, ok := now[paths[input.GetPath()]]; ok {
					input.Hash = inputHash(b)
				}
			}
		}
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(idx)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(p), 0o755)
	}
	if err == nil {
		tmp := p + ".tmp"
		if err = os.WriteFile(tmp, b, 0o644); err == nil {
			err = os.Rename(tmp, p)
		}
	}
	if err != nil {
		_ = os.Remove(p)
		fmt.Fprintf(stdout, "warning: could not keep the codegen index (%v); the next run compares nothing\n", err)
	}
}

// explainIndex prints, when W17_CODEGEN_EXPLAIN is set, which areas the index
// says this run's change touches.
func explainIndex(stdout io.Writer, idx *codegenpb.CodegenIndex, in *runInputs) {
	if os.Getenv("W17_CODEGEN_EXPLAIN") == "" {
		return
	}
	if idx == nil {
		fmt.Fprintln(stdout, "codegen index: none usable — a full run")
		return
	}
	dirty, ok := dirtyAreas(idx, in)
	if !ok {
		fmt.Fprintln(stdout, "codegen index: an input was added or removed — a full run")
		return
	}
	fmt.Fprintf(stdout, "codegen index: %d of %d areas changed: %s\n", len(dirty), len(idx.GetAreas()), strings.Join(dirty, ", "))
}

// priorIndex is the index a partial run sends (prior_index): the kept index
// minus every area whose outputs are no longer what the last run left — a
// file edited, missing, or never recorded. The engine regenerates an area
// the index does not list, so a dropped area only costs time.
func priorIndex(root, engine string, lock []byte) *codegenpb.CodegenIndex {
	idx := loadIndex(root, engine, lock)
	if idx == nil {
		return nil
	}
	m, err := loadWrittenManifest(root)
	if err != nil || m == nil || m.LastRun == nil {
		return nil
	}
	paths, ok := indexPaths(idx)
	if !ok {
		return nil
	}
	scaffolds := map[string]bool{}
	for _, s := range m.LastRun.Scaffolds {
		scaffolds[s] = true
	}
	intact := func(rel string) bool {
		target, err := containedJoin(root, rel)
		if err != nil {
			return false
		}
		if want, ok := m.Files[rel]; ok {
			got, err := fileDigest(target)
			return err == nil && got == want
		}
		if scaffolds[rel] {
			_, err := os.Lstat(target)
			return err == nil
		}
		return false
	}
	out := proto.Clone(idx).(*codegenpb.CodegenIndex)
	out.Areas = nil
areas:
	for _, a := range idx.GetAreas() {
		for _, id := range undelta(a.GetOutputs()) {
			if int(id) >= len(paths) || !intact(paths[id]) {
				continue areas
			}
		}
		out.Areas = append(out.Areas, a)
	}
	return out
}

// keptWrites are the files of the areas a partial run kept, read from the
// checkout, so that everything after the run (formatting, the record of what
// codegen wrote, the prune) sees the whole output, as after a full run. A
// scaffold goes back as generate-if-missing: it is the author's.
func keptWrites(root string, idx *codegenpb.CodegenIndex) ([]*codegenpb.GeneratedFile, error) {
	if idx == nil {
		return nil, nil
	}
	paths, ok := indexPaths(idx)
	if !ok {
		return nil, fmt.Errorf("codegen: the engine's index is damaged — run again with --force")
	}
	scaffolds := map[string]bool{}
	if m, err := loadWrittenManifest(root); err == nil && m != nil && m.LastRun != nil {
		for _, s := range m.LastRun.Scaffolds {
			scaffolds[s] = true
		}
	}
	var out []*codegenpb.GeneratedFile
	for _, a := range idx.GetAreas() {
		if !a.GetKept() {
			continue
		}
		for _, id := range undelta(a.GetOutputs()) {
			if int(id) >= len(paths) {
				return nil, fmt.Errorf("codegen: the engine's index is damaged — run again with --force")
			}
			rel := paths[id]
			target, err := containedJoin(root, rel)
			if err != nil {
				return nil, err
			}
			b, err := os.ReadFile(target)
			if err != nil {
				return nil, fmt.Errorf("codegen: %s (of %s, which the run kept as it was) cannot be read — run again: %w", rel, a.GetId(), err)
			}
			out = append(out, &codegenpb.GeneratedFile{RelativePath: rel, Contents: b, IfMissing: scaffolds[rel]})
		}
	}
	return out, nil
}

// omittable are the inputs a run may send by name and hash alone: those the
// last run's index lists with the hash they have now, when the engine that
// made it takes omitted inputs (CodegenIndex.takes_omitted). Keyed by the
// index's names, valued by the hash.
func omittable(idx *codegenpb.CodegenIndex, in *runInputs) map[string][]byte {
	if !idx.GetTakesOmitted() {
		return nil
	}
	paths, ok := indexPaths(idx)
	if !ok {
		return nil
	}
	now := indexInputs(in)
	out := map[string][]byte{}
	for _, i := range idx.GetInputs() {
		if int(i.GetPath()) >= len(paths) {
			return nil
		}
		name := paths[i.GetPath()]
		if name == "infra.yaml" {
			continue // not a file of the request's lists
		}
		b, ok := now[name]
		if !ok {
			continue
		}
		if h := inputHash(b); bytes.Equal(h, i.GetHash()) && len(b) > 0 {
			out[name] = h
		}
	}
	return out
}
