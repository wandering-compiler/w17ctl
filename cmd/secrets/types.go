package secrets

// The semantic types of an environment's values (sdk lib/configtype): codegen
// writes a `# type <VAR> <type> …` marker above each typed variable of a
// service's env file, and a value the type refuses would refuse the binary's
// boot. These checks refuse it before the deploy: `secrets list --check` for
// the values it can read (the environment variables; a secret's value it
// never sees), `secrets fetch` for every value it delivers.

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/wandering-compiler/sdk/go/lib/configtype"
	"gopkg.in/yaml.v3"
	// Every DSN provider's parser, so a typed DSN is held to its reader's
	// rules whatever kind it is.
	// The DSN providers a client may link: lib/egress (http_client) pulls the
	// service host's runtime, which the client never carries (publish-w17ctl's
	// layering check), and the KV provider is the SDK's internal. Those kinds
	// are checked here by kind and scheme; the service checks them in full at
	// boot.
	_ "github.com/wandering-compiler/sdk/go/lib/egress/mail"
	_ "github.com/wandering-compiler/sdk/go/lib/kvfs/azblob"
	_ "github.com/wandering-compiler/sdk/go/lib/kvfs/s3"
)

// readTypeMarkers is, per service, its typed variables.
func readTypeMarkers(servicesDir string) (map[string]map[string]configtype.Spec, error) {
	examples, _ := filepath.Glob(filepath.Join(servicesDir, "*", ".env.example"))
	out := map[string]map[string]configtype.Spec{}
	for _, ex := range examples {
		b, err := os.ReadFile(ex) // #nosec G304 -- the project's own rendered file
		if err != nil {
			return nil, err
		}
		m, err := configtype.Markers(b)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", ex, err)
		}
		if len(m) > 0 {
			out[filepath.Base(filepath.Dir(ex))] = m
		}
	}
	return out, nil
}

// typeProblems holds each typed variable's value to its type. value answers
// a service's value of a key, and false when it is not known here (unset, or
// a secret's value `secrets list` cannot read). One line per wrong value,
// naming the service, the key and the environment.
func typeProblems(env string, types map[string]map[string]configtype.Spec, value func(svc, key string) (string, bool)) []string {
	var out []string
	svcs := make([]string, 0, len(types))
	for s := range types {
		svcs = append(svcs, s)
	}
	sort.Strings(svcs)
	for _, svc := range svcs {
		keys := make([]string, 0, len(types[svc]))
		for k := range types[svc] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v, ok := value(svc, k)
			if !ok {
				continue
			}
			s := types[svc][k]
			if err := s.Check(v); err != nil {
				out = append(out, fmt.Sprintf("%s/%s in %s: %v (its type: %s)", svc, k, env, err, s.Marker(k)[len("# type "+k+" "):]))
			}
		}
	}
	return out
}

// fileValues is, per service, the values its env file writes (the defaults
// a key the console does not hold keeps).
func fileValues(servicesDir string) (map[string]map[string]string, error) {
	examples, _ := filepath.Glob(filepath.Join(servicesDir, "*", ".env.example"))
	out := map[string]map[string]string{}
	for _, ex := range examples {
		b, err := os.ReadFile(ex) // #nosec G304 -- the project's own rendered file
		if err != nil {
			return nil, err
		}
		vals := map[string]string{}
		for _, l := range strings.Split(string(b), "\n") {
			if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok && !strings.HasPrefix(k, "#") {
				vals[k] = envUnquote(v)
			}
		}
		out[filepath.Base(filepath.Dir(ex))] = vals
	}
	return out, nil
}

// composeNames are the names the stack's compose files answer to in its
// networks, beside the services of an env file: every service a
// services/<svc>/compose.yaml declares, and its network aliases. The private
// proxy has no env file of its own and answers as <domain>-private, the
// address codegen gives a private surface's callers (01a2b9c2).
func composeNames(servicesDir string) (map[string]bool, error) {
	files, _ := filepath.Glob(filepath.Join(servicesDir, "*", "compose.yaml"))
	out := map[string]bool{}
	for _, f := range files {
		b, err := os.ReadFile(f) // #nosec G304 -- the project's own rendered file
		if err != nil {
			return nil, err
		}
		var doc struct {
			Services map[string]struct {
				Networks yaml.Node `yaml:"networks"`
			} `yaml:"services"`
		}
		if err := yaml.Unmarshal(b, &doc); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		for name, s := range doc.Services {
			out[name] = true
			// networks is a list of names or a map of name → settings; only
			// the map carries aliases.
			var nets map[string]struct {
				Aliases []string `yaml:"aliases"`
			}
			if s.Networks.Kind == yaml.MappingNode && s.Networks.Decode(&nets) == nil {
				for _, n := range nets {
					for _, a := range n.Aliases {
						out[a] = true
					}
				}
			}
		}
	}
	return out, nil
}

// serviceNotes are an environment's warnings about its internal services:
// an address that names a service the stack does not run (`host_port
// service=…` markers, with the value the environment sets or else the file's
// own), and a storage or business tier that no address of the stack reaches.
// extra are the further names the stack answers to (composeNames): a
// service without an env file, a network alias.
// value answers a service's value of a key as the environment sets it, false
// for one not known here. A key the deploy sets itself (deploySet: a cloud
// target's address of a service) is the target's, not checked here.
func serviceNotes(env string, types map[string]map[string]configtype.Spec, files map[string]map[string]string, extra map[string]bool, deploySet map[string]map[string]bool, value func(svc, key string) (string, bool)) []string {
	stack := map[string]bool{}
	for svc := range files {
		stack[svc] = true
	}
	for n := range extra {
		stack[n] = true
	}
	reached := map[string]bool{}
	var out []string
	svcs := make([]string, 0, len(types))
	for s := range types {
		svcs = append(svcs, s)
	}
	sort.Strings(svcs)
	for _, svc := range svcs {
		keys := make([]string, 0, len(types[svc]))
		for k := range types[svc] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			s := types[svc][k]
			if s.Service == "" {
				continue
			}
			if deploySet[svc][k] {
				// The target wires it to the service codegen named.
				reached[s.Service] = true
				continue
			}
			v, ok := value(svc, k)
			if !ok {
				v = files[svc][k]
			}
			host := configtype.HostOf(v)
			if host == "" {
				continue
			}
			reached[host] = true
			if !stack[host] {
				out = append(out, fmt.Sprintf("%s/%s in %s reaches %s, which is no service of the stack (codegen wired %s)", svc, k, env, host, s.Service))
			}
		}
	}
	names := make([]string, 0, len(stack))
	for svc := range stack {
		names = append(names, svc)
	}
	sort.Strings(names)
	for _, svc := range names {
		if (strings.HasSuffix(svc, "-storage") || strings.HasSuffix(svc, "-business")) && !reached[svc] && len(reached) > 0 {
			out = append(out, fmt.Sprintf("%s: no address of the stack in %s reaches it — a tier nothing calls, or a caller's address points elsewhere", svc, env))
		}
	}
	return out
}
