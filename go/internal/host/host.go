// Package host mirrors the Lockers Go host extension contract
// (github.com/latenighthack/lockers/go/lockers) until that module exists. Names and shapes match
// the agreed contract exactly, so switching to the real package is an import change. Do not add
// behaviour here that the Lockers host will not provide.
package host

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"google.golang.org/grpc"
)

// Dialect selects SQL flavour. Memory is in-process SQLite (always real SQL).
type Dialect string

const (
	SQLite   Dialect = "sqlite"
	Postgres Dialect = "postgres"
	Memory   Dialect = "memory"
)

// Migration is one versioned, per-dialect schema step owned by an extension. Memory uses the
// SQLite SQL.
type Migration struct {
	Version int
	Name    string
	SQL     map[Dialect]string
}

// Extension is a feature the host composes before opening storage.
type Extension interface {
	Name() string
	Migrations() []Migration
	Register(r Registrar) error
	Start(ctx context.Context, deps HostDeps) error
	Stop(ctx context.Context) error
}

// Registrar mounts public gRPC services, raw HTTP routes and privileged services.
type Registrar interface {
	GRPC(desc *grpc.ServiceDesc, impl any)
	HTTP(pattern string, h http.Handler)
	Privileged(desc *grpc.ServiceDesc, impl any)
}

// Tx is the transaction handle shared with Lockers' own writes.
type Tx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// DB runs work inside the host's transactional boundary.
type DB interface {
	InTx(ctx context.Context, fn func(Tx) error) error
	Raw() *sql.DB
}

// Clock is injectable so tests can advance time without real sleeps.
type Clock interface {
	Now() time.Time
}

// WorkScheduler is the only way extensions get woken: one-shot deadlines or post-commit wakes.
// There is no periodic discovery.
type WorkScheduler interface {
	Schedule(partition string, due time.Time)
	WakeAfterCommit(tx Tx, partition string)
	Subscribe(partition string, fn func(ctx context.Context))
}

// Metrics is a minimal counter/timing sink. Never label with session, account or subject ids.
type Metrics interface {
	Count(name string, tags map[string]string)
}

// LockersDomain is the domain write API (CommitBatch etc.). Stubbed until Lockers L2.
type LockersDomain interface{}

type HostDeps struct {
	DB      DB
	Dialect Dialect
	Clock   Clock
	Wake    WorkScheduler
	Lockers LockersDomain
	Metrics Metrics
}
