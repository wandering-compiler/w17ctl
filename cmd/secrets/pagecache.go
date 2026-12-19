package secrets

// The SSR page cache of a gateway that renders a static frontend for bots
// (frontend.ssr), as its .env.example names it: codegen writes
//
//	# ssr page-cache <store>|none
//
// in the gateway's SSR block. <store> is the store of the alias of feature
// SSR_PAGE_CACHE that serves the gateway's domain; `none` means no alias.
// The runtime the checks describe (the gateway's SSR page cache):
//   - no alias: the gateway caches the pages in a temporary directory of each
//     replica, not shared and lost on restart, and only warns at boot, in
//     production too;
//   - an alias whose store's W17_STORE_<NAME>_DSN is unset or empty: the
//     gateway refuses to start in production (and warns under W17_ENV=dev,
//     caching in a temporary directory).

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// pageCache is one gateway's SSR page cache: the store's name and variable,
// or none (Store == "").
type pageCache struct {
	Store  string
	EnvKey string
}

// parsePageCacheMarker reads the `# ssr page-cache` marker of one
// .env.example: ok is false for a service that renders no frontend.
func parsePageCacheMarker(src string, body []byte) (pc pageCache, ok bool, err error) {
	for i, raw := range strings.Split(string(body), "\n") {
		f := strings.Fields(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "#")))
		if !strings.HasPrefix(strings.TrimSpace(raw), "#") || len(f) < 2 || f[0] != "ssr" || f[1] != "page-cache" {
			continue
		}
		at := fmt.Sprintf("%s:%d", src, i+1)
		if len(f) != 3 {
			return pageCache{}, false, fmt.Errorf("%s: the page cache marker is `# ssr page-cache <store>|none`", at)
		}
		if ok {
			return pageCache{}, false, fmt.Errorf("%s: a second page cache marker", at)
		}
		ok = true
		if f[2] != "none" {
			pc = pageCache{Store: f[2], EnvKey: storeEnvKey(f[2])}
		}
	}
	return pc, ok, nil
}

// readPageCaches is, per service that renders a frontend for bots, its page
// cache.
func readPageCaches(servicesDir string) (map[string]pageCache, error) {
	examples, _ := filepath.Glob(filepath.Join(servicesDir, "*", ".env.example"))
	out := map[string]pageCache{}
	for _, ex := range examples {
		b, err := os.ReadFile(ex) // #nosec G304 -- the project's own rendered file
		if err != nil {
			return nil, err
		}
		pc, ok, err := parsePageCacheMarker(ex, b)
		if err != nil {
			return nil, err
		}
		if ok {
			out[filepath.Base(filepath.Dir(ex))] = pc
		}
	}
	return out, nil
}

// pageCacheNote is one gateway's line: Text, and OK when its pages are on a
// shared store whose variable holds a value.
type pageCacheNote struct {
	Text string
	OK   bool
}

// pageCacheNotes says, per gateway that renders a frontend for bots, where
// its pages are cached in env and what is wrong with it. set reports whether
// a service's key holds a value (present and not empty). No line is a
// refusal: an unset store's variable already fails the checks as a declared
// key, and the line says what it would do to the gateway.
func pageCacheNotes(env string, caches map[string]pageCache, set func(svc, key string) bool) []pageCacheNote {
	svcs := make([]string, 0, len(caches))
	for s := range caches {
		svcs = append(svcs, s)
	}
	sort.Strings(svcs)
	var out []pageCacheNote
	for _, svc := range svcs {
		pc := caches[svc]
		switch {
		case pc.Store == "":
			out = append(out, pageCacheNote{Text: fmt.Sprintf("%s: no store alias of feature SSR_PAGE_CACHE serves it, so in %s each replica caches the rendered pages in a temporary directory — not shared between replicas, lost on every restart. "+
				"Declare an OBJECT store and an alias (writer: WRITER_SYSTEM, feature: FEATURE_SSR_PAGE_CACHE) in proto/project.proto's (w17.project), run codegen, then `w17ctl secrets set --env %s --store <name>`", svc, env, env)})
		case !set(svc, pc.EnvKey):
			out = append(out, pageCacheNote{Text: fmt.Sprintf("%s: its SSR page cache is the store %s, and %s is not set in %s — the gateway refuses to start in production (`w17ctl secrets set --env %s --store %s`)", svc, pc.Store, pc.EnvKey, env, env, pc.Store)})
		default:
			out = append(out, pageCacheNote{Text: fmt.Sprintf("%s: SSR page cache on the store %s (%s set)", svc, pc.Store, pc.EnvKey), OK: true})
		}
	}
	return out
}
