package devconfig

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"

	"gopkg.in/yaml.v3"
)

// Slot is one host-published, w17ctl-overridable port found in the
// project's rendered compose tree. The override knob is an env var of
// the form `${VAR:-default}` in a service's `ports:` mapping — that is
// the single source of truth for "which ports can w17ctl rewrite".
type Slot struct {
	// Key is the stable slot identifier — equal to EnvVar, so a slot's
	// assigned port survives across re-introspection.
	Key string

	// EnvVar is the environment variable that overrides the host port
	// (e.g. SHOP_GATEWAY_HOST_PORT). w17ctl sets this in the compose
	// subprocess env on `stack up`.
	EnvVar string

	// Default is the compose default (the `:-N` value), 0 if the
	// mapping used `${VAR}` with no default.
	Default int

	// Container is the in-container port the host port maps to (for
	// display only).
	Container int

	// Service is the compose service name the port belongs to.
	Service string

	// Source is the project-relative compose file the slot came from.
	Source string
}

// portVarRE matches a managed short-form port mapping, with an OPTIONAL
// leading host-interface prefix (the bind-host feature):
//
//	${VAR:-8080}:8080                          (no prefix — legacy)
//	${W17_BIND_HOST:-127.0.0.1}:${VAR:-8080}:8080   (env-driven bind host)
//	127.0.0.1:${VAR:-8080}:8080                (literal host IP)
//
// The prefix is non-capturing, so the capture groups are unchanged:
// 1=var, 2=default (optional), 3=container. The prefix alternates a
// compose `${…}` expression, a literal IPv4, or a bracketed IPv6.
var portVarRE = regexp.MustCompile(`^(?:(?:\$\{[^}]*\}|[0-9.]+|\[[0-9A-Fa-f:]+\]):)?\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-(\d+))?\}:(\d+)$`)

// composeFile is the minimal slice of a compose document we read:
// service names and their short-form `ports:` lists. Long-form port
// entries (a list of maps) are not emitted by w17 codegen; a file that
// uses them fails this unmarshal and is skipped best-effort.
type composeFile struct {
	Services map[string]struct {
		Ports []string `yaml:"ports"`
	} `yaml:"services"`
}

// composeIncludes is the `include:` list of compose.w17.yaml: the bundle
// compose files the stack actually runs. An entry is a path, or (the long
// form) a map whose `path` is one path or a list of them.
type composeIncludes struct {
	Include []yaml.Node `yaml:"include"`
}

// includedBundles returns the project-relative compose files
// compose.w17.yaml includes, cleaned, and whether it has an `include:` list
// at all (an unreadable or include-less file says nothing about the
// bundles).
func includedBundles(root string) (map[string]bool, bool) {
	data, err := os.ReadFile(filepath.Join(root, "compose.w17.yaml"))
	if err != nil {
		return nil, false
	}
	var ci composeIncludes
	if err := yaml.Unmarshal(data, &ci); err != nil || len(ci.Include) == 0 {
		return nil, false
	}
	out := map[string]bool{}
	add := func(n *yaml.Node) {
		if n.Kind == yaml.ScalarNode && n.Value != "" {
			out[filepath.Clean(filepath.FromSlash(n.Value))] = true
		}
	}
	for i := range ci.Include {
		n := &ci.Include[i]
		switch n.Kind {
		case yaml.ScalarNode:
			add(n)
		case yaml.MappingNode:
			for j := 0; j+1 < len(n.Content); j += 2 {
				if n.Content[j].Value != "path" {
					continue
				}
				v := n.Content[j+1]
				if v.Kind == yaml.SequenceNode {
					for _, e := range v.Content {
						add(e)
					}
				} else {
					add(v)
				}
			}
		}
	}
	return out, true
}

// IntrospectSlots scans a project's rendered compose tree for managed
// host-port slots and the full set of compose service names. It reads
// `<root>/compose.w17.yaml` (infra: DBs, NATS, tracing),
// `<root>/w17/compose.frontend.yaml` (the frontends, when the project has
// any) plus every `<root>/<servicesDir>/*/compose.yaml` (the per-bundle
// binaries) that compose.w17.yaml includes — every one when it has no
// `include:` list.
//
// Best-effort: a compose file that is missing or unparsable is skipped
// rather than failing the scan — slots only exist once codegen has run,
// and a half-generated tree should still let the rest be managed.
// Returns slots sorted by (Source, Service, EnvVar) and service names
// sorted alphabetically.
func IntrospectSlots(root, servicesDir string) ([]Slot, []string, error) {
	if root == "" {
		return nil, nil, fmt.Errorf("devconfig: IntrospectSlots: empty root")
	}
	var files []string
	files = append(files, filepath.Join(root, "compose.w17.yaml"))
	// The frontends' compose (w17/compose.frontend.yaml): a node frontend's
	// port and every dev server's.
	files = append(files, filepath.Join(root, "w17", "compose.frontend.yaml"))
	if servicesDir != "" {
		matches, err := filepath.Glob(filepath.Join(root, servicesDir, "*", "compose.yaml"))
		if err != nil {
			return nil, nil, fmt.Errorf("devconfig: glob bundles: %w", err)
		}
		sort.Strings(matches)
		// Only the bundles compose.w17.yaml includes are part of the stack.
		// A bundle directory it does not include is left over (a tier
		// folded into a composed binary keeps its old compose.yaml in a
		// checkout whose output predates the orphan prune), and compose
		// never publishes its ports. Read anyway, it could take a slot from
		// the binary that does publish it, since the first file naming a
		// variable drives the slot: a leftover `core-admin/compose.yaml`
		// with `${CORE_ADMIN_HOST_PORT}` sorts before `core-server/`, and
		// `stack up` then read the admin's addresses from the leftover
		// bundle and left the running binary's CORE_ADMIN_DPOP_ORIGIN on
		// the default port.
		included, known := includedBundles(root)
		for _, m := range matches {
			if known {
				rel, err := filepath.Rel(root, m)
				if err != nil || !included[filepath.Clean(rel)] {
					continue
				}
			}
			files = append(files, m)
		}
	}

	var slots []Slot
	serviceSet := map[string]bool{}
	seenVar := map[string]bool{}

	for _, abs := range files {
		data, err := os.ReadFile(abs)
		if err != nil {
			continue // missing file — skip
		}
		var cf composeFile
		if err := yaml.Unmarshal(data, &cf); err != nil {
			continue // long-form ports or non-compose YAML — skip
		}
		rel, relErr := filepath.Rel(root, abs)
		if relErr != nil {
			rel = abs
		}
		// Stable per-file service order.
		names := make([]string, 0, len(cf.Services))
		for name := range cf.Services {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			serviceSet[name] = true
			for _, raw := range cf.Services[name].Ports {
				m := portVarRE.FindStringSubmatch(raw)
				if m == nil {
					continue // literal / random-host port — not w17ctl-managed
				}
				varName := m[1]
				if seenVar[varName] {
					continue // a var drives at most one slot
				}
				seenVar[varName] = true
				def, _ := strconv.Atoi(m[2]) // empty -> 0
				container, _ := strconv.Atoi(m[3])
				slots = append(slots, Slot{
					Key:       varName,
					EnvVar:    varName,
					Default:   def,
					Container: container,
					Service:   name,
					Source:    rel,
				})
			}
		}
	}

	sort.Slice(slots, func(i, j int) bool {
		if slots[i].Source != slots[j].Source {
			return slots[i].Source < slots[j].Source
		}
		if slots[i].Service != slots[j].Service {
			return slots[i].Service < slots[j].Service
		}
		return slots[i].EnvVar < slots[j].EnvVar
	})

	services := make([]string, 0, len(serviceSet))
	for name := range serviceSet {
		services = append(services, name)
	}
	sort.Strings(services)

	return slots, services, nil
}
