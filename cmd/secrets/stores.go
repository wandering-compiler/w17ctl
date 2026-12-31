package secrets

// A project's stores, as each rendered service's .env.example names them
// (decision named-stores-and-aliases §4.7, the discovery marker). A store is
// one physical place for every service that opens it, so its one variable,
// W17_STORE_<NAME>_DSN, must carry the same value in every one of them:
// `secrets set --store` writes it to all of them at once, and `secrets fetch`
// refuses an environment whose services of one store disagree.
//
// Per store a service opens, codegen writes, in this order:
//
//	# store <name> <OBJECT|KV> <reader|writer> [eviction=none|allowed]
//	W17_STORE_<NAME>_DSN=
//	# legacy <name> <OLD_VARIABLE>        (zero or more)
//
// Both comment lines are comments: sopsenv.Parse and expectedKeys count no
// key for them.

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// storeUse is one store a service opens.
type storeUse struct {
	Name     string // the declared name, e.g. my-s3-storage
	Kind     string // OBJECT | KV
	Access   string // reader | writer
	Eviction string // none | allowed | "" (not stated)
	EnvKey   string // W17_STORE_<NAME>_DSN
	// Legacy are the store's 0.2 variables for this service, in the
	// marker's order — a value the console still holds under one of them is
	// delivered under EnvKey through 0.3.
	Legacy []string
}

// storeEnvKey is a store's variable: W17_STORE_ + its name upper-cased, every
// character other than A-Z and 0-9 as `_`, + _DSN.
func storeEnvKey(name string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(name) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return "W17_STORE_" + b.String() + "_DSN"
}

// parseStoreMarkers reads the store markers of one .env.example. A marker
// that does not read as the contract says is refused naming its line: it is
// codegen's output, and a store misread here would be fanned out, or checked,
// wrongly.
func parseStoreMarkers(src string, body []byte) ([]storeUse, error) {
	var out []storeUse
	idx := map[string]int{}
	for i, raw := range strings.Split(string(body), "\n") {
		line := strings.TrimSpace(raw)
		if !strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(strings.TrimSpace(strings.TrimPrefix(line, "#")))
		if len(f) == 0 || (f[0] != "store" && f[0] != "legacy") {
			continue
		}
		at := fmt.Sprintf("%s:%d", src, i+1)
		switch f[0] {
		case "store":
			// A comment that only begins with the word (prose) is no marker:
			// a marker's third word is its kind.
			if len(f) < 4 || (f[2] != "OBJECT" && f[2] != "KV") {
				continue
			}
			if len(f) > 5 {
				return nil, fmt.Errorf("%s: a store marker is `# store <name> <OBJECT|KV> <reader|writer> [eviction=none|allowed]`", at)
			}
			u := storeUse{Name: f[1], Kind: f[2], Access: f[3], EnvKey: storeEnvKey(f[1])}
			if u.Access != "reader" && u.Access != "writer" {
				return nil, fmt.Errorf("%s: store %s has access %q, want reader or writer", at, u.Name, u.Access)
			}
			if len(f) == 5 {
				ev, ok := strings.CutPrefix(f[4], "eviction=")
				if !ok || (ev != "none" && ev != "allowed") {
					return nil, fmt.Errorf("%s: store %s: %q is not eviction=none or eviction=allowed", at, u.Name, f[4])
				}
				u.Eviction = ev
			}
			if j, dup := idx[u.Name]; dup {
				// A repeat that agrees is one store marked by two tiers of one
				// process (two gateways of a composed binary, codegen before
				// 30. 12. 2026): merged, a writer if either writes. One that
				// disagrees on what the store is cannot be both.
				prev := &out[j]
				if prev.Kind != u.Kind || (prev.Eviction != "" && u.Eviction != "" && prev.Eviction != u.Eviction) {
					return nil, fmt.Errorf("%s: store %s is marked twice, differently (%s %s, then %s %s)", at, u.Name, prev.Kind, prev.Eviction, u.Kind, u.Eviction)
				}
				if u.Access == "writer" {
					prev.Access = "writer"
				}
				if prev.Eviction == "" {
					prev.Eviction = u.Eviction
				}
				continue
			}
			idx[u.Name] = len(out)
			out = append(out, u)
		case "legacy":
			if len(f) != 3 {
				continue // prose, not a marker
			}
			j, ok := idx[f[1]]
			if !ok {
				return nil, fmt.Errorf("%s: legacy line for store %s, which no `# store` marker above it names", at, f[1])
			}
			out[j].Legacy = append(out[j].Legacy, f[2])
		}
	}
	return out, nil
}

// serviceStores is, per service, the stores it opens.
type serviceStores map[string][]storeUse

// readStores reads the store markers of every servicesDir/<service>/.env.example.
func readStores(servicesDir string) (serviceStores, error) {
	examples, _ := filepath.Glob(filepath.Join(servicesDir, "*", ".env.example"))
	out := serviceStores{}
	for _, ex := range examples {
		b, err := os.ReadFile(ex) // #nosec G304 -- the project's own rendered file
		if err != nil {
			return nil, err
		}
		us, err := parseStoreMarkers(ex, b)
		if err != nil {
			return nil, err
		}
		if len(us) > 0 {
			out[filepath.Base(filepath.Dir(ex))] = us
		}
	}
	return out, nil
}

// openers is, per store name, the services that open it (sorted), and its
// variable.
func (s serviceStores) openers() (map[string][]string, map[string]string) {
	svcs, keys := map[string][]string{}, map[string]string{}
	for svc, us := range s {
		for _, u := range us {
			svcs[u.Name] = append(svcs[u.Name], svc)
			keys[u.Name] = u.EnvKey
		}
	}
	for _, l := range svcs {
		sort.Strings(l)
	}
	return svcs, keys
}

// names is every store a service of the stack opens, sorted.
func (s serviceStores) names() []string {
	svcs, _ := s.openers()
	out := make([]string, 0, len(svcs))
	for n := range svcs {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// storeFanOut is `secrets set --store <name>`'s write: the one value, for
// every service that opens the store, under its variable. A store no service
// opens is refused naming the ones some do.
func storeFanOut(stores serviceStores, name, value string, plain bool) ([]envValue, []string, error) {
	svcs, keys := stores.openers()
	if len(svcs[name]) == 0 {
		have := "the stack opens no store"
		if n := stores.names(); len(n) > 0 {
			have = "the stores it opens: " + strings.Join(n, ", ")
		}
		return nil, nil, fmt.Errorf("no service of the stack opens a store %q (%s)", name, have)
	}
	out := make([]envValue, 0, len(svcs[name]))
	for _, svc := range svcs[name] {
		out = append(out, envValue{service: svc, key: keys[name], value: value, plain: plain})
	}
	return out, svcs[name], nil
}

// storeKeyWarnings: a store's variable written for some of the services that
// open the store, or naming different places among them. Every service of a
// store must name the same place (the credentials in it may differ, so a
// job's may be narrower — splitStores), and what the others hold on the
// console is not readable here without a read code — so a write that does not
// itself set every one of them, all in one place, is told to use --store.
func storeKeyWarnings(env string, stores serviceStores, values []envValue) []string {
	svcs, keys := stores.openers()
	byKey := map[string]string{}
	for n, k := range keys {
		byKey[k] = n
	}
	// store → service → value written
	written := map[string]map[string]string{}
	var order []string
	var out []string
	unknown := map[string]bool{}
	for _, v := range values {
		name, ok := byKey[v.key]
		if !ok {
			if strings.HasPrefix(v.key, "W17_STORE_") && !unknown[v.key] {
				unknown[v.key] = true
				out = append(out, fmt.Sprintf("%s/%s names no store the stack opens (the stores it opens: %s) — a misspelt store variable is never read", v.service, v.key, strings.Join(stores.names(), ", ")))
			}
			continue
		}
		if written[name] == nil {
			written[name] = map[string]string{}
			order = append(order, name)
		}
		written[name][v.service] = v.value
	}
	sort.Strings(order)
	for _, name := range order {
		var others []string
		distinct := map[string]bool{}
		for _, svc := range svcs[name] {
			if v, ok := written[name][svc]; ok {
				distinct[storePlace(v)] = true
			} else {
				others = append(others, svc)
			}
		}
		switch {
		case len(distinct) > 1:
			out = append(out, fmt.Sprintf("%s is store %s's variable, and this write gives its services different places — one store is one place: set it once for all of them with `w17ctl secrets set --env %s --store %s`", keys[name], name, env, name))
		case len(others) > 0:
			out = append(out, fmt.Sprintf("%s is store %s's variable, which %s also open(s) — each must name the same place (only the credentials in it may differ), or the deploy refuses the split store: set it for all of them with `w17ctl secrets set --env %s --store %s`", keys[name], name, strings.Join(others, ", "), env, name))
		}
	}
	return out
}
