// Package secrets wires `w17ctl secrets <leaf>` — a project's secret and
// environment values, which the console holds: `set` / `unset` / `list` /
// `pull` / `fetch` (and `open` / `exec` for a sealed pull), plus `field-key`.
// The console is the only source of those values since w17 0.3: `init` and
// `encrypt` (the age path — a key in the lock, a committed `.secrets.age`)
// are refused naming the console flow, and `backend` is deprecated.
package secrets

// Cmd is the parent of `w17ctl secrets <leaf>`.
type Cmd struct {
	Init    InitCmd    `cmd:"" hidden:"" help:"Retired in w17 0.3: the age path is gone — secret values come only from the console (secrets set; the deploy's secrets fetch)."`
	Encrypt EncryptCmd `cmd:"" hidden:"" help:"Retired in w17 0.3: the age path is gone — secret values come only from the console (secrets set; the deploy's secrets fetch)."`
	Backend BackendCmd `cmd:"" help:"Deprecated (removed in v0.4): set the deploy-boundary materialiser — plain (the default) | eso | vault | cloud-csi. The parked eso / vault / cloud-csi work only on codegen v0.1/v0.2; a v0.3 lock has no backend (plain). Re-signs the lock."`

	// An environment's values, held by the console — the only place they live.
	Set     SetCmd     `cmd:"" help:"Write values of an environment to the console: --env E SERVICE KEY…, each asked for without echo (or dotenv lines on stdin), or --dir DIR for every DIR/<service>.env in one write (up to 1000 values). Every form merges: the keys written are set, every other key of the environment stays as it was (remove one with secrets unset). Sealed here to a write grant (a code from the project's page, five minutes, one command); read them back with secrets pull."`
	Unset   UnsetCmd   `cmd:"" help:"Remove one value of an environment from the console (it is kept, marked removed, and no longer deployed)."`
	Copy    CopyCmd    `cmd:"" help:"Copy a value to another service or key of the same environment ON THE CONSOLE — it is never read out: --env E FROM TO, each SERVICE/KEY or _global/KEY. A copy that writes a secret asks for a write code. --move removes the source (a rename)."`
	Promote PromoteCmd `cmd:"" help:"Move a value every service holds alike into ONE global value (_global): --env E KEY [--as NEW] [--services a,b]. Compared and moved on the console; refused, naming them, when the services' values differ."`
	List    ListCmd    `cmd:"" help:"The keys of an environment on the console, with no read code: an environment variable with its value, a secret as set or empty — never a secret's value. --check compares them with the stack's declared keys. To learn whether a value is set, use this, not a read code."`
	Pull    PullCmd    `cmd:"" help:"Read one service's values of an environment back, as dotenv: --env E SERVICE, after a read code from the project's page (your password). They arrive sealed to a key made for this read; --seal-to RECIPIENT keeps what is written encrypted (age)."`
	Open    OpenCmd    `cmd:"" help:"Decrypt a secrets pull --seal-to file to stdout (the age identity file: --key or $W17_AGE_KEY_FILE)."`
	Exec    ExecCmd    `cmd:"" help:"Run a command with a secrets pull --seal-to file's values in its environment, writing nothing readable: secrets exec FILE -- CMD…"`
	Fetch   FetchCmd   `cmd:"" help:"A deploy's fetch: --env E --out DIR, with W17_TOKEN of a machine account given Deploy access to E. Checks the values against each service's .env.example, then writes DIR/<service>.env (--json: <service>.json). What the deploy workflows run."`

	FieldKey FieldKeyCmd `cmd:"" name:"field-key" help:"Print a field-encryption keyring for W17_FIELD_KEYS (the key of CRYPTED_SECRET columns): a fresh 1:<key>, or --rotate <current> to append the next version (new values then encrypt with it, the old ones keep decrypting). Set it on the console (w17ctl secrets set --env <env> <svc> W17_FIELD_KEYS); keep it — without it those columns are unreadable."`
}

// secretsBackends are the materialisers the lock's secrets.backend may
// name. "plain" (the default) covers the env_file/secretKeyRef wiring the
// deploy's fetched values feed; the rest are deploy-boundary
// materialisers that emit a documented manifest stub — see
// production-secrets.md.
var secretsBackends = map[string]bool{
	"plain": true, "eso": true, "vault": true, "cloud-csi": true,
}
