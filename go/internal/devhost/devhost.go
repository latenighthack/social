// Package devhost is a minimal stand-in for the Lockers Go host, used to run and test Social
// extensions before github.com/latenighthack/lockers/go exists. It is replaced by the real host
// (lockerstest for tests) once Lockers L0 lands. It opens SQLite, runs extension migrations once,
// mounts services on a ktbuf server and provides a fake-able clock and one-shot wake scheduler.
package devhost

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	ktbuf "github.com/latenighthack/ktbuf/go"
	"github.com/latenighthack/social/go/internal/host"
	"google.golang.org/grpc"
	_ "modernc.org/sqlite"
)

type Host struct {
	db       *sql.DB
	dialect  host.Dialect
	clock    host.Clock
	wake     *Scheduler
	exts     []host.Extension
	server   *ktbuf.Server
	mux      *http.ServeMux
	priv     *ktbuf.Server
	started  []host.Extension
}

// Open creates a host on an SQLite DSN (use ":memory:" style DSNs via Memory()).
func Open(ctx context.Context, dsn string, clock host.Clock, exts ...host.Extension) (*Host, error) {
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // single SQLite-owning connection
	if _, err := db.ExecContext(ctx, "PRAGMA foreign_keys=ON; PRAGMA busy_timeout=5000;"); err != nil {
		return nil, err
	}
	if clock == nil {
		clock = SystemClock{}
	}
	h := &Host{db: db, dialect: host.SQLite, clock: clock, exts: exts, server: ktbuf.NewServer(), priv: ktbuf.NewServer(), mux: http.NewServeMux()}
	h.wake = NewScheduler(clock)
	for _, e := range exts {
		if err := e.Register(registrar{h}); err != nil {
			return nil, fmt.Errorf("%s: register: %w", e.Name(), err)
		}
	}
	if err := h.migrate(ctx); err != nil {
		return nil, err
	}
	deps := host.HostDeps{DB: txDB{db}, Dialect: h.dialect, Clock: clock, Wake: h.wake, Metrics: nopMetrics{}}
	for _, e := range exts {
		if err := e.Start(ctx, deps); err != nil {
			_ = h.Shutdown(ctx)
			return nil, fmt.Errorf("%s: start: %w", e.Name(), err)
		}
		h.started = append(h.started, e)
	}
	h.mux.Handle("/api/", h.server)
	h.mux.Handle("/ws_", h.server)
	return h, nil
}

// Memory opens a fresh private in-memory database.
func Memory(ctx context.Context, clock host.Clock, exts ...host.Extension) (*Host, error) {
	return Open(ctx, fmt.Sprintf("file:mem%d?mode=memory&cache=shared", time.Now().UnixNano()), clock, exts...)
}

func (h *Host) migrate(ctx context.Context) error {
	if _, err := h.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS ext_migrations(ext TEXT NOT NULL, version INTEGER NOT NULL, PRIMARY KEY(ext, version))`); err != nil {
		return err
	}
	for _, e := range h.exts {
		ms := append([]host.Migration(nil), e.Migrations()...)
		sort.Slice(ms, func(i, j int) bool { return ms[i].Version < ms[j].Version })
		for _, m := range ms {
			var n int
			if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ext_migrations WHERE ext=? AND version=?`, e.Name(), m.Version).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				continue
			}
			q, ok := m.SQL[host.SQLite]
			if !ok {
				return fmt.Errorf("%s migration %d has no sqlite SQL", e.Name(), m.Version)
			}
			tx, err := h.db.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, q); err != nil {
				tx.Rollback()
				return fmt.Errorf("%s migration %d (%s): %w", e.Name(), m.Version, m.Name, err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO ext_migrations(ext, version) VALUES(?, ?)`, e.Name(), m.Version); err != nil {
				tx.Rollback()
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h *Host) Handler() http.Handler           { return h.mux }
func (h *Host) PrivilegedHandler() http.Handler { return h.priv }
func (h *Host) DB() *sql.DB                     { return h.db }
func (h *Host) Wake() *Scheduler                { return h.wake }

func (h *Host) Shutdown(ctx context.Context) error {
	for i := len(h.started) - 1; i >= 0; i-- {
		_ = h.started[i].Stop(ctx)
	}
	h.wake.Close()
	return h.db.Close()
}

type registrar struct{ h *Host }

func (r registrar) GRPC(desc *grpc.ServiceDesc, impl any)       { r.h.server.RegisterService(desc, impl) }
func (r registrar) Privileged(desc *grpc.ServiceDesc, impl any) { r.h.priv.RegisterService(desc, impl) }
func (r registrar) HTTP(pattern string, hd http.Handler)        { r.h.mux.Handle(pattern, hd) }

type txDB struct{ db *sql.DB }

func (t txDB) Raw() *sql.DB { return t.db }
func (t txDB) InTx(ctx context.Context, fn func(host.Tx) error) error {
	tx, err := t.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

type nopMetrics struct{}

func (nopMetrics) Count(string, map[string]string) {}

type SystemClock struct{}

func (SystemClock) Now() time.Time { return time.Now() }

// FakeClock is advanced manually; Advance fires due one-shot wakes on schedulers bound to it.
type FakeClock struct {
	mu   sync.Mutex
	now  time.Time
	subs []func()
}

func NewFakeClock(t time.Time) *FakeClock { return &FakeClock{now: t} }
func (c *FakeClock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *FakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	subs := append([]func(){}, c.subs...)
	c.mu.Unlock()
	for _, s := range subs {
		s()
	}
}
func (c *FakeClock) onAdvance(fn func()) { c.mu.Lock(); c.subs = append(c.subs, fn); c.mu.Unlock() }
