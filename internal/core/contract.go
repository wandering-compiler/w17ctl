package core

import (
	"errors"
	"fmt"
	"os"
)

// Exit codes — part of w17ctl's contract (documented in w17ctl/README.md,
// "Exit codes"). A script may branch on them; none is ever repurposed.
//
//	0   ok
//	1   operational error (network, credential, missing file, a bug)
//	2/3/4  `migrate check` only: a decision is open / decision files need
//	    tidying / changes not generated or not pinned
//	5   a gate failed: verify drift, pentest findings, stress thresholds,
//	    review merge / compat refusing a BREAKING change, failed tests
//	80  usage error (kong's parse error)
const (
	ExitOK          = 0
	ExitOperational = 1
	ExitGateFailed  = 5
	ExitUsage       = 80
)

// gateError is an error whose exit code is ExitGateFailed. It wraps, so the
// message and errors.As/Is on the cause are unchanged.
type gateError struct{ err error }

func (e gateError) Error() string { return e.err.Error() }
func (e gateError) Unwrap() error { return e.err }

// ExitCode is kong.ExitCoder: kong's FatalIfErrorf exits with it.
func (e gateError) ExitCode() int { return ExitGateFailed }

// GateFailed marks err as "a gate failed" (exit 5): the command ran and the
// answer was no — drift, a violated control, a breached threshold, a blocked
// merge, a failing test. An operational failure (the gate could not be run)
// stays a plain error (exit 1). nil stays nil.
func GateFailed(err error) error {
	if err == nil {
		return nil
	}
	return gateError{err: err}
}

// GateFailedf is GateFailed(fmt.Errorf(format, args...)).
func GateFailedf(format string, args ...any) error {
	return GateFailed(fmt.Errorf(format, args...))
}

// IsGateFailure reports whether err (or anything it wraps) is a gate failure.
func IsGateFailure(err error) bool {
	var g gateError
	return errors.As(err, &g)
}

// Deprecated prints the one-line warning a deprecated form gets in 0.3 (it
// still works) naming its replacement; 0.4 removes the old form. To Stderr,
// so a command's stdout (often parsed) is unchanged.
func Deprecated(old, replacement string) {
	fmt.Fprintf(Stderr, "w17ctl: warning: %s is deprecated and goes away in 0.4 — use %s\n", old, replacement)
}

// DeprecatedEnvs maps a retired environment variable to the one that
// replaces it. A command flag reading both lists the new one first (kong
// takes the first set), and Run warns when only the old one is set.
var DeprecatedEnvs = map[string]string{
	"CONSOLE_STORAGE_ADDR": EnvConsoleAddrVar,
	"W17_URL":              EnvConsoleAddrVar,
}

// WarnDeprecatedEnv warns once when the retired variable old is set and its
// replacement is not (when both are set the replacement wins and the old
// one is ignored — also worth a line, as it is surely a leftover).
func WarnDeprecatedEnv(old string) {
	repl, ok := DeprecatedEnvs[old]
	if !ok || os.Getenv(old) == "" {
		return
	}
	if os.Getenv(repl) != "" {
		fmt.Fprintf(Stderr, "w17ctl: warning: %s is ignored (%s is set) — drop it; %s goes away in 0.4\n", old, repl, old)
		return
	}
	Deprecated("the environment variable "+old, repl)
}
