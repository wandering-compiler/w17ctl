package testsuite

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os/exec"
	"sort"
	"strings"
	"time"
)

// A container that restarts gets a NEW host port.
//
// Every published port of a `w17ctl test` stack is dynamic (analyzeCompose
// remaps them so parallel runs never collide), and Docker hands out a fresh
// one each time the container starts. The endpoints were resolved ONCE, right
// after `up --wait`; a gateway that crashed and came back a second later was
// then being probed on a port nothing listens on any more, and the run ended
// with "the stack did not come up, so NO test ran" — about a stack that had
// come up, gone away and come back, on a port the message did not name.
//
// So a failed connection asks docker again where the endpoint is now (a
// bounded number of times), and a run that gives up says what became of the
// SERVICE — exited with a code, restarting, unhealthy — rather than blaming a
// stack that never started.

// endpointProbe re-asks the running stack about a discovered endpoint. Nil
// on Config means "no stack to ask" (an explicit URL, or a unit test), and
// every caller treats it that way.
type endpointProbe interface {
	// resolve answers the endpoint's CURRENT URL, from docker. An error means
	// docker could not say (the service is not running, say) — not that the
	// URL is unchanged.
	resolve(name string) (string, error)
	// diagnose describes the service behind the endpoint when it is NOT
	// running normally ("service "gw" is exited with code 137 …"), and is ""
	// when it is up or nothing can be said.
	diagnose(name string) string
	// restarted reports whether docker says the endpoint's container started
	// again since discovery — a new container id, a new start time or a
	// higher restart count. known is false when docker could not say (no
	// baseline was taken, or the container cannot be inspected now): a port
	// that differs is then reported as a change, never as a restart.
	restarted(name string) (restarted, known bool)
}

// endpointResolveEvery is the gap between two re-resolutions of a failing
// endpoint: each is a `docker compose port` round trip, so they are spaced,
// and they continue for the WHOLE wait window — a container that takes ten
// seconds to come back is found on its new port at the tenth.
//
// endpointMoveMax bounds how many times one wait FOLLOWS a move. Only a move
// counts: an answer naming the same port, or docker unable to say (the
// container is between its stop and its start), is the restart still in
// progress, not a step of a loop. Counted that way, five asks in the first
// five seconds of a fifteen-second window used the budget up before the
// container was back. A port that keeps moving is a restart loop, which the
// diagnosis then names. Vars so the tests can shorten them.
var (
	endpointResolveEvery = time.Second
	endpointMoveMax      = 5
)

// discoveredEndpoint is where discovery found an endpoint: which service, on
// which container port, under which path. Only DISCOVERED endpoints can be
// re-resolved; an explicit --mcp / --admin URL is the operator's and is
// probed as given.
type discoveredEndpoint struct {
	svc           string
	containerPort int
	path          string
	// rpc: a gRPC listener, which the suite is given as grpc://host:port.
	// resolve must answer in the same form, or a port that did not move
	// reads as an endpoint that did (grpc://localhost:N → http://localhost:N).
	rpc bool
}

// composeProbe is the endpointProbe over a running compose project.
type composeProbe struct {
	c         *Config
	files     []string
	project   string
	root      string
	endpoints map[string]discoveredEndpoint
	// baseline is each discovered service's container as docker reported it
	// right after discovery (remember); restarted compares against it.
	baseline map[string]containerState
}

// containerState is what docker says about one service's container: which
// container it is, when it last started, and how often docker restarted it.
// Any of the three changing is a restart; the host port alone is not
// evidence of one.
type containerState struct {
	ID           string
	StartedAt    string
	RestartCount int
}

// remember records the container behind every discovered endpoint, so a
// failed run can say whether one restarted rather than infer it from a port.
// A service docker cannot describe is left out (restarted then says
// "unknown").
func (p *composeProbe) remember() {
	p.baseline = map[string]containerState{}
	for _, ep := range p.endpoints {
		if _, done := p.baseline[ep.svc]; done {
			continue
		}
		if st, err := p.containerState(ep.svc); err == nil {
			p.baseline[ep.svc] = st
		}
	}
}

func (p *composeProbe) restarted(name string) (bool, bool) {
	ep, ok := p.endpoints[name]
	if !ok {
		return false, false
	}
	before, ok := p.baseline[ep.svc]
	if !ok {
		return false, false
	}
	now, err := p.containerState(ep.svc)
	if err != nil {
		return false, false
	}
	return now != before, true
}

// containerState asks docker for the service's container: its id from
// `docker compose ps -a -q`, then its start time and restart count from
// `docker inspect`. A service with several containers is not described (its
// replicas would have to be told apart), and neither is one with none.
func (p *composeProbe) containerState(svc string) (containerState, error) {
	full := []string{"compose"}
	for _, f := range p.files {
		full = append(full, "-f", f)
	}
	full = append(full, "-p", p.project, "--project-directory", p.root, "ps", "-a", "-q", svc)
	out, err := outputCmd(exec.Command("docker", full...))
	if err != nil {
		return containerState{}, err
	}
	ids := strings.Fields(string(out))
	if len(ids) != 1 {
		return containerState{}, fmt.Errorf("service %q has %d containers", svc, len(ids))
	}
	out, err = outputCmd(exec.Command("docker", "inspect", "-f", "{{.Id}} {{.State.StartedAt}} {{.RestartCount}}", ids[0]))
	if err != nil {
		return containerState{}, err
	}
	var st containerState
	if _, err := fmt.Sscanf(strings.TrimSpace(string(out)), "%s %s %d", &st.ID, &st.StartedAt, &st.RestartCount); err != nil {
		return containerState{}, fmt.Errorf("unexpected `docker inspect` output %q: %w", out, err)
	}
	return st, nil
}

// sameListener reports whether two endpoint URLs name the same host and
// port. The scheme is not compared: an RPC listener is given to the suite as
// grpc://host:port while other paths spell the same h2c port http://, and
// two spellings of one port are not a move.
func sameListener(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	if errA != nil || errB != nil || ua.Host == "" || ub.Host == "" {
		return a == b
	}
	return ua.Host == ub.Host && ua.Path == ub.Path
}

func (p *composeProbe) resolve(name string) (string, error) {
	ep, ok := p.endpoints[name]
	if !ok {
		return "", fmt.Errorf("%s was not discovered", name)
	}
	port, _, err := p.c.servicePortOnce(p.files, p.project, p.root, ep.svc, ep.containerPort)
	if err != nil {
		return "", err
	}
	if ep.rpc {
		return fmt.Sprintf("%slocalhost:%d", rpcScheme, port), nil
	}
	return fmt.Sprintf("http://localhost:%d%s", port, ep.path), nil
}

func (p *composeProbe) diagnose(name string) string {
	ep, ok := p.endpoints[name]
	if !ok {
		return ""
	}
	full := []string{"compose"}
	for _, f := range p.files {
		full = append(full, "-f", f)
	}
	full = append(full, "-p", p.project, "--project-directory", p.root)
	ps, err := outputCmd(exec.Command("docker", append(append([]string{}, full...), "ps", "-a", "--format", "json")...))
	if err != nil {
		return ""
	}
	state, known := serviceState(ps, ep.svc)
	switch {
	case !known:
		// The service is not in the project at all any more: its container
		// was removed (a `down`, a `docker rm` from outside).
		if len(parsePsRows(ps)) == 0 {
			return fmt.Sprintf("the compose project %q has no containers left — the stack was removed while the run was using it", p.project)
		}
		return fmt.Sprintf("service %q has no container left in compose project %q — it was removed while the run was using it", ep.svc, p.project)
	case state == "":
		return "" // running normally: the endpoint itself is the problem
	}
	msg := fmt.Sprintf("service %q is %s", ep.svc, state)
	logs, lerr := outputCmd(exec.Command("docker", append(append([]string{}, full...), "logs", "--no-color", "--no-log-prefix", "--tail", fmt.Sprint(notReadyLogTail), ep.svc)...))
	if lerr == nil && len(bytes.TrimSpace(logs)) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "%s; the last %d lines of its log:\n", msg, notReadyLogTail)
		for _, line := range strings.Split(strings.TrimRight(string(logs), "\n"), "\n") {
			b.WriteString("  " + line + "\n")
		}
		return strings.TrimRight(b.String(), "\n")
	}
	return msg
}

// psRow is one service row of `docker compose ps --format json`.
type psRow struct {
	Service  string
	State    string
	Health   string
	ExitCode int
}

// parsePsRows reads `docker compose ps --format json` — one JSON object per
// line, or one array on older Compose. Unparseable input yields no rows.
func parsePsRows(ps []byte) []psRow {
	var rows []psRow
	if trimmed := bytes.TrimSpace(ps); bytes.HasPrefix(trimmed, []byte("[")) {
		_ = json.Unmarshal(trimmed, &rows)
	} else {
		for _, line := range bytes.Split(trimmed, []byte("\n")) {
			var r psRow
			if json.Unmarshal(line, &r) == nil && r.Service != "" {
				rows = append(rows, r)
			}
		}
	}
	return rows
}

// notUpState describes a row that is not up — "exited with code 137",
// "restarting", "running (unhealthy)" — or "" for a row that is: running
// (and healthy, when it has a healthcheck), or a one-shot that exited 0.
func notUpState(r psRow) string {
	switch {
	case r.State == "running" && (r.Health == "" || r.Health == "healthy"):
		return ""
	case r.State == "exited" && r.ExitCode == 0:
		return ""
	}
	state := r.State
	if r.Health != "" {
		state += " (" + r.Health + ")"
	}
	if r.State == "exited" {
		state += fmt.Sprintf(" with code %d", r.ExitCode)
	}
	return state
}

// serviceState is notUpState for one service; known is false when the
// project has no container for it. A service with several replicas reports
// the first that is not up, in a stable order.
func serviceState(ps []byte, svc string) (state string, known bool) {
	var states []string
	for _, r := range parsePsRows(ps) {
		if r.Service != svc {
			continue
		}
		known = true
		if s := notUpState(r); s != "" {
			states = append(states, s)
		}
	}
	sort.Strings(states)
	if len(states) > 0 {
		return states[0], true
	}
	return "", known
}

// stackChangedDuringRun is what a FAILED suite run appends when the stack
// under it moved: an endpoint whose port is not the one the suite was given,
// or a service that is no longer up. The failures after that point are the
// stack's, and a list of ✗ alone reads as broken tests. "" when nothing
// changed — the failures are the tests'.
//
// A restart is claimed only when docker reports one (restarted). The port
// alone is not evidence: the same port under another scheme (grpc:// vs
// http://) is no change at all, and a port that differs while docker says the
// container never restarted is reported as what it is, without blaming a
// restart that did not happen — a false "its container restarted" sent
// readers of a real test failure to look at the stack instead.
func stackChangedDuringRun(probe endpointProbe, endpoints map[string]string) string {
	if probe == nil {
		return ""
	}
	names := make([]string, 0, len(endpoints))
	for name, u := range endpoints {
		if u != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var notes []string
	for _, name := range names {
		if d := probe.diagnose(name); d != "" {
			notes = append(notes, fmt.Sprintf("the %s endpoint went away during the run: %s", name, d))
			continue
		}
		now, err := probe.resolve(name)
		if err != nil || sameListener(now, endpoints[name]) {
			continue
		}
		switch restarted, known := probe.restarted(name); {
		case restarted:
			notes = append(notes, fmt.Sprintf("the %s endpoint moved from %s to %s during the run — docker reports its container restarted, "+
				"so the checks that failed after the restart were talking to a port nothing served", name, endpoints[name], now))
		case known:
			notes = append(notes, fmt.Sprintf("the %s endpoint is published at %s, not at %s as the suite was given — docker reports no restart of its container", name, now, endpoints[name]))
		default:
			notes = append(notes, fmt.Sprintf("the %s endpoint moved from %s to %s during the run (docker could not say whether its container restarted)", name, endpoints[name], now))
		}
	}
	if len(notes) == 0 {
		return ""
	}
	return "the stack changed under the suite (this is not a test failure):\n  " + strings.Join(notes, "\n  ")
}
