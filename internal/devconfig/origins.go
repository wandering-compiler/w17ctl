package devconfig

import (
	"fmt"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// originSuffixes are the variables beside a `<PREFIX>_HOST_PORT` that name the
// address the surface is reached at, and so carry its host port:
// `<PREFIX>_DPOP_ORIGIN` (the origin DPoP proofs are checked against),
// `<PREFIX>_PUBLIC_HOST` (absolute download URLs) and `<PREFIX>_PUBLIC_URL`
// (the MCP surface's URL, `<D>_GATEWAY_MCP_PUBLIC_URL`).
var originSuffixes = []string{"_DPOP_ORIGIN", "_PUBLIC_HOST", "_PUBLIC_URL"}

// OriginOverrides is what a surface's address variables must say once
// `stack up` has published it on another host port: service → variable →
// value, for the compose override `stack up` layers over the project's files.
//
// A container reads these variables from its bundle's `.env` (env_file), and
// the defaults there name the compose default port (`http://localhost:8080`).
// `stack up` assigns a port from the workspace's block and passes it to compose
// as `<PREFIX>_HOST_PORT`, which moves the published port and nothing inside
// the container. A browser then signs its DPoP proof for the port it really
// calls, and the gateway refuses every request: "proof htu does not match the
// request".
//
// Only a value that still names the default is moved: a URL on localhost (or
// 127.0.0.1) whose port is the slot's compose default or the `<PREFIX>_HOST_PORT`
// the bundle's `.env` names. A value the project set to anything else (a tunnel,
// a real host) is its own choice and stays.
func OriginOverrides(root string, slots []Slot, ports map[string]int) map[string]map[string]string {
	out := map[string]map[string]string{}
	envs := map[string]map[string]string{}
	for _, s := range slots {
		assigned, ok := ports[s.EnvVar]
		prefix, isHostPort := strings.CutSuffix(s.EnvVar, "_HOST_PORT")
		if !ok || !isHostPort || s.Service == "" || s.Source == "" {
			continue
		}
		dir := filepath.Dir(filepath.Join(root, s.Source))
		env, seen := envs[dir]
		if !seen {
			env = readDotEnv(filepath.Join(dir, ".env.defaults"))
			for k, v := range readDotEnv(filepath.Join(dir, ".env")) {
				env[k] = v
			}
			envs[dir] = env
		}
		defaults := map[int]bool{}
		if s.Default > 0 {
			defaults[s.Default] = true
		}
		if n, err := strconv.Atoi(env[s.EnvVar]); err == nil && n > 0 {
			defaults[n] = true
		}
		if defaults[assigned] {
			continue
		}
		for _, suffix := range originSuffixes {
			key := prefix + suffix
			moved, ok := movePort(env[key], defaults, assigned)
			if !ok {
				continue
			}
			if out[s.Service] == nil {
				out[s.Service] = map[string]string{}
			}
			out[s.Service][key] = moved
		}
	}
	return out
}

// movePort returns raw with its port replaced by assigned, when raw is a
// localhost URL on one of the default ports.
func movePort(raw string, defaults map[int]bool, assigned int) (string, bool) {
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", false
	}
	host := u.Hostname()
	if host != "localhost" && host != "127.0.0.1" {
		return "", false
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || !defaults[port] {
		return "", false
	}
	u.Host = host + ":" + strconv.Itoa(assigned)
	return u.String(), true
}

// OriginOverrideYAML renders OriginOverrides as a compose file, or "" when
// there is nothing to move. Its `environment:` entries win over the bundle's
// env_file, which is what makes the move reach the container.
func OriginOverrideYAML(over map[string]map[string]string) string {
	if len(over) == 0 {
		return ""
	}
	services := make([]string, 0, len(over))
	for s := range over {
		services = append(services, s)
	}
	sort.Strings(services)
	var b strings.Builder
	b.WriteString("# Written by `w17ctl stack up` for one invocation: the surfaces' addresses\n")
	b.WriteString("# moved to the host ports it assigned.\nservices:\n")
	for _, s := range services {
		fmt.Fprintf(&b, "  %s:\n    environment:\n", s)
		keys := make([]string, 0, len(over[s]))
		for k := range over[s] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "      %s: %q\n", k, over[s][k])
		}
	}
	return b.String()
}
