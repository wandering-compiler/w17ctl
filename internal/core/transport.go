package core

import (
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/wandering-compiler/sdk/go/tooling/devhost"
)

// w17ctl ALWAYS dials the console over TLS. A real console is reached over a
// TLS endpoint (a deployed instance behind a load balancer with a real cert);
// for local development the console is fronted by a TLS-terminating proxy
// (Caddy in the dev compose) holding the self-signed dev cert. There is no
// plaintext path — the console gateway itself stays a plain h2c listener, but
// w17ctl never talks to it directly; it talks to the terminator.
//
// gRPC has no native https:// — the scheme in a grpc.NewClient target is a
// NAME RESOLVER, and TLS is a separate dial option. So a console address may
// optionally carry an http(s)/grpc(s) scheme for readability; w17ctl strips it
// for the dial target (ConsoleTarget) and the transport is always TLS
// regardless.
//
// Verification is ZERO-CONFIG:
//
//   - Remote dials verify against the system roots (a real public cert). No
//     env, no flags — a deployed console just works.
//   - Loopback dials (localhost / 127.0.0.1 / ::1) additionally trust the
//     compiled-in dev CA (devca.crt, committed alongside dev/certs), so the
//     dev TLS terminator's self-signed cert verifies with no env either. The
//     dev CA is trust-scoped to loopback ONLY — it is never added to the root
//     set for a remote host, so a leaked dev CA key cannot MITM a real domain.
//
// The sole remaining knob is a DEV escape hatch:
//
//	W17_CONSOLE_TLS_SKIP_VERIFY "true" encrypts without verifying the server
//	                            cert at all (for ad-hoc terminators the dev CA
//	                            doesn't cover).

// devCACert is the committed dev CA certificate (public — the private key is
// dev-only and never ships). It is trusted ONLY for loopback dials so a
// zero-env `w17ctl login localhost:…` verifies the dev terminator's cert. Kept
// a copy in this package because go:embed can't reach outside the module.
//
//go:embed devca.crt
var devCACert []byte

// ConsoleTarget returns the bare gRPC dial target (host:port) for
// grpc.NewClient, stripping an http(s)/grpc(s) scheme. A scheme that gRPC
// itself resolves (dns://, unix://, passthrough://) is left attached so the
// resolver still receives it.
func ConsoleTarget(addr string) string {
	_, target := splitConsoleScheme(addr)
	noteConsoleAddr(addr)
	return target
}

// lastConsoleAddr is the address of the most recent console dial.
//
// It exists for DIAGNOSTICS, and for one specific failure: the top-level
// error handler explains an auth refusal, and it resolved the console by
// calling ResolveConsoleAddr("") — with an empty flag value, so it never saw
// the `--console` the command was given nor the W17_CONSOLE_ADDR it read.
// With no stored login that chain falls through to the COMPILED default, so
// every such message named api.w17.app whichever console had actually been
// dialed. An operator following "set W17_CONSOLE_ADDR=<that>" would then bind
// their token to the wrong console and be refused by the very check meant to
// protect them.
//
// Recorded HERE because this is the one function every dial passes through,
// so it cannot drift from what was really contacted.
var (
	lastConsoleMu   sync.Mutex
	lastConsoleAddr string
)

func noteConsoleAddr(addr string) {
	if addr == "" {
		return
	}
	lastConsoleMu.Lock()
	lastConsoleAddr = addr
	lastConsoleMu.Unlock()
}

// LastConsoleAddr returns the console this process most recently dialed, or
// "" if it has not dialed one. Prefer it over re-resolving when explaining a
// failure: re-resolution answers "where would we go", this answers "where did
// we go", and only the second can be wrong in a way the reader acts on.
func LastConsoleAddr() string {
	lastConsoleMu.Lock()
	defer lastConsoleMu.Unlock()
	return lastConsoleAddr
}

// ConsoleTransportCreds returns the transport credentials for a console dial.
// Always TLS (see the package note above). addr selects the trust set: a
// loopback target additionally trusts the compiled-in dev CA.
func ConsoleTransportCreds(addr string) grpc.DialOption {
	return grpc.WithTransportCredentials(credentials.NewTLS(consoleTLSConfig(os.Getenv, addr)))
}

// splitConsoleScheme splits an optional readability scheme off addr. It only
// recognizes the http(s)/grpc(s) schemes; any other "scheme://" (a gRPC
// resolver target) is left whole so the resolver still receives it.
func splitConsoleScheme(addr string) (scheme, target string) {
	for _, s := range []string{"https", "grpcs", "http", "grpc"} {
		if rest, ok := strings.CutPrefix(addr, s+"://"); ok {
			return s, rest
		}
	}
	return "", addr
}

// CheckConsoleAddr refuses an address that names a console by a web-style
// scheme with no port — `https://api.w17.app`. The scheme is only a
// readability prefix and is stripped; what is left has no port, so gRPC dials
// 443, where the console's WEB front answers with a 404 in text/plain. That
// arrived as "rpc error: code = Unimplemented … unexpected HTTP status code
// 404" (found verifying rc.60), which names nothing the reader
// did. A bare host:port, a host with a port behind a scheme, and a resolver
// target (dns://, unix://) all pass untouched.
func CheckConsoleAddr(addr string) error {
	scheme, target := splitConsoleScheme(addr)
	if scheme == "" || target == "" {
		return nil
	}
	if _, _, err := net.SplitHostPort(target); err == nil {
		return nil
	}
	return fmt.Errorf("console address %q has no port — that is a web address, and a console is dialed on its gRPC port\n"+
		"  fix: use host:port, e.g. grpcs://%s:50051", addr, strings.TrimSuffix(target, "/"))
}

// consoleTLSConfig builds the client tls.Config for a dial to addr. Default is
// verify-against-system-roots; a loopback target additionally trusts the
// compiled-in dev CA (see the package note). W17_CONSOLE_TLS_SKIP_VERIFY=true
// is the last-resort DEV escape hatch, for a development host only
// (devhost.IsLocal), and it says so on stderr every time: set in a shell
// profile or a pipeline, it must not quietly turn off the verification of a
// production console. For any other host it is ignored, and says that too.
func consoleTLSConfig(getenv func(string) string, addr string) *tls.Config {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if strings.EqualFold(getenv("W17_CONSOLE_TLS_SKIP_VERIFY"), "true") {
		if devhost.IsLocal(addr) {
			_, _ = fmt.Fprintf(skipVerifyWarn, "warning: W17_CONSOLE_TLS_SKIP_VERIFY=true: the certificate of %s is not verified\n", addr)
			cfg.InsecureSkipVerify = true //nolint:gosec // G402: explicit DEV escape hatch behind a named env knob, development hosts only; default verifies against system roots.
			return cfg
		}
		_, _ = fmt.Fprintf(skipVerifyWarn, "warning: W17_CONSOLE_TLS_SKIP_VERIFY=true is ignored for %s: it applies to a development host only "+
			"(localhost, a private address, a compose service name); the certificate is verified\n", addr)
	}
	// Loopback dials add the compiled-in dev CA to the root set so the dev TLS
	// terminator's self-signed cert verifies with zero env. Scoped to loopback
	// so the dev CA can never validate a remote host.
	if isLoopbackTarget(addr) {
		cfg.RootCAs = loopbackRootPool()
	}
	return cfg
}

// skipVerifyWarn is where the skip-verify warnings go; the tests replace it.
var skipVerifyWarn io.Writer = os.Stderr

// loopbackRootPool returns the system roots plus the compiled-in dev CA. It
// clones the system pool so real certs still verify on a loopback dial; if the
// system pool is unavailable it falls back to a pool holding only the dev CA.
func loopbackRootPool() *x509.CertPool {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	pool.AppendCertsFromPEM(devCACert)
	return pool
}

// isLoopbackTarget reports whether addr's host is a loopback address/name
// (localhost, 127.0.0.1, ::1). The scheme and port are stripped first.
func isLoopbackTarget(addr string) bool {
	_, target := splitConsoleScheme(addr)
	host := target
	if h, _, err := net.SplitHostPort(target); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}
