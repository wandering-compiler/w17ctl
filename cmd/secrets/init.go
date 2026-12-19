package secrets

import (
	"fmt"
)

// retiredAgePath is why `secrets init` and `secrets encrypt` no longer run:
// since w17 0.3 the console is the only source of a project's secret values,
// and there is one way to resolve them — the deploy fetches them from the
// console and hands them to the process as environment variables. A second
// path (an age key in the lock, a committed `.secrets.age`) meant checks
// spread over every place a value could come from.
//
// The 0.3 runtimes still read a `.secrets.age` a project ships, and warn that
// w17 0.4 stops reading it; this is what the refusal tells the user to do
// instead.
const retiredAgePath = "the age secrets path (an age key in the lock, a committed .secrets.age) is retired in w17 0.3 — secret values come only from the console:\n" +
	"  w17ctl secrets set --env <env> <service> KEY…   write values (asked for without echo), or --dir DIR for every DIR/<service>.env\n" +
	"  w17ctl secrets list --env <env> --check         see what is set against what the stack declares\n" +
	"  w17ctl secrets fetch --env <env> --out DIR      what the deploy runs: the values reach each service as environment variables\n" +
	"A .secrets.age the project already ships is still read by 0.3 runtimes (with a warning) and no longer from 0.4: move its values to the console with `w17ctl secrets set`, then delete it and the key."

// InitCmd is `w17ctl secrets init`, refused since w17 0.3 (retiredAgePath).
// The flags stay so a script that still passes them gets the reason, not a
// flag error.
type InitCmd struct {
	LockPath string `name:"lock" placeholder:"PATH" default:"w17/lock.yaml" hidden:"" help:"Ignored."`
	Console  string `name:"console" placeholder:"grpcs://HOST:PORT" hidden:"" help:"Ignored."`
	KeyFile  string `name:"key-file" placeholder:"PATH" hidden:"" help:"Ignored."`
	Force    bool   `name:"force" hidden:"" help:"Ignored."`
}

func (c *InitCmd) Run() error {
	return fmt.Errorf("secrets init: %s", retiredAgePath)
}
