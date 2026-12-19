// Package pgtarget opens a PostgreSQL target the way the migration applier
// does, for every w17ctl command that reads or writes one directly (the
// fixture seed and dump, a data migration's try-run): the same DSN — a
// `--target` or W17_TARGET_<CONN> value — must not connect one way for the
// migrations and another for the rows that follow them.
package pgtarget

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/wandering-compiler/sdk/go/lib/dbsession"
)

// DSN is dsn with the session pins and the sslmode default every w17
// PostgreSQL connection carries (dbsession.ApplyPGDSNParams): TLS unless the
// DSN or PGSSLMODE says otherwise.
func DSN(dsn string) string { return dbsession.ApplyPGDSNParams(dsn) }

// Err is the error to report for a failed connection to dsn: a TLS refusal
// caused by the sslmode default says how to get past it.
func Err(dsn string, err error) error { return dbsession.PGConnectError(dsn, err) }

// Connect opens a connection to dsn (see DSN) with the server's WARNINGs
// printed to stderr. pgx drops notices unless asked, and a seed says things
// at apply time that must not vanish — the role seed warns, for one, when it
// withdraws a preset that accounts still hold (most often a renamed key).
func Connect(ctx context.Context, dsn string) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(DSN(dsn))
	if err != nil {
		return nil, err
	}
	cfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) {
		if n.Severity == "WARNING" {
			fmt.Fprintf(os.Stderr, "⚠️  WARNING: %s\n", n.Message)
		}
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, Err(dsn, err)
	}
	return conn, nil
}

// SeedLockTimeout bounds how long one statement of a seed waits for a lock
// another session holds (lock_timeout, transaction-local) — the value the
// generated binary's seed uses. A seed upserts rows a running application or
// a developer's own SQL session may hold; without the bound it waits for that
// session to end while holding every row it already wrote, and the only way
// out is the command's deadline, which names nothing. With it the statement
// fails naming the lock (SQLSTATE 55P03) and the whole seed rolls back.
//
// Every w17ctl path that executes a rendered seed (`fixtures apply`, the
// `stack build` reseed) runs SeedLockTimeoutSQL first in its transaction.
var SeedLockTimeout = 30 * time.Second

// SeedLockTimeoutSQL is the statement that applies SeedLockTimeout to the
// current transaction.
func SeedLockTimeoutSQL() string {
	return fmt.Sprintf("SET LOCAL lock_timeout = %d", SeedLockTimeout.Milliseconds())
}
