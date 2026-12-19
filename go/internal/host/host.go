// Package host re-exports the Lockers Go host extension contract
// (github.com/latenighthack/lockers/go/lockers) under the names Social code was written against.
// New code may import lockers directly; these aliases exist so feature packages stay stable.
package host

import "github.com/latenighthack/lockers/go/lockers"

type (
	Dialect       = lockers.Dialect
	Migration     = lockers.Migration
	Extension     = lockers.Extension
	Registrar     = lockers.Registrar
	Tx            = lockers.Tx
	DB            = lockers.DB
	Clock         = lockers.Clock
	Timer         = lockers.Timer
	WorkScheduler = lockers.WorkScheduler
	Metrics       = lockers.Metrics
	LockersDomain = lockers.LockersDomain
	HostDeps      = lockers.HostDeps
	SQLTx         = lockers.SQLTx
)

const (
	SQLite   = lockers.DialectSQLite
	Postgres = lockers.DialectPostgres
	Memory   = lockers.DialectMemory
)
