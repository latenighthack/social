// Package devhost is a thin compatibility wrapper over the real Lockers Go host
// (github.com/latenighthack/lockers/go/lockers), kept so Social tests written before Lockers L0
// keep their shape. Prefer lockerstest.Start in new tests.
package devhost

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"github.com/latenighthack/lockers/go/lockers"
	"github.com/latenighthack/lockers/go/lockerstest"
)

type (
	FakeClock   = lockerstest.FakeClock
	SystemClock = lockers.SystemClock
)

func NewFakeClock(t time.Time) *FakeClock { return lockerstest.NewFakeClock(t) }

type Host struct {
	host  *lockers.Host
	deps  lockers.HostDeps
	clock lockers.Clock
}

// Open boots a host on SQLite at dsn (empty dsn means in-process memory SQL).
func Open(ctx context.Context, dsn string, clock lockers.Clock, exts ...lockers.Extension) (*Host, error) {
	if clock == nil {
		clock = lockers.SystemClock{}
	}
	cfg := lockers.Config{Storage: lockers.StorageMemory, Clock: clock, AdminToken: "dev-admin", PeerToken: "dev-peer"}
	if dsn != "" {
		cfg.Storage, cfg.DSN = lockers.StorageSQLite, dsn
	}
	lh, err := lockers.New(cfg)
	if err != nil {
		return nil, err
	}
	h := &Host{host: lh, clock: clock}
	if err := lh.Register(&capture{h: h}); err != nil {
		return nil, err
	}
	for _, e := range exts {
		if err := lh.Register(e); err != nil {
			return nil, err
		}
	}
	if err := lh.Open(ctx); err != nil {
		return nil, err
	}
	return h, nil
}

// Memory opens a fresh private in-memory host.
func Memory(ctx context.Context, clock lockers.Clock, exts ...lockers.Extension) (*Host, error) {
	return Open(ctx, "", clock, exts...)
}

func (h *Host) Handler() http.Handler              { return h.host.Handler() }
func (h *Host) PrivilegedHandler() http.Handler    { return h.host.PrivilegedHandler() }
func (h *Host) DB() *sql.DB                        { return h.deps.DB.Raw() }
func (h *Host) Deps() lockers.HostDeps             { return h.deps }
func (h *Host) Lockers() *lockers.Host             { return h.host }
func (h *Host) Shutdown(ctx context.Context) error { return h.host.Shutdown(ctx) }

// Armed reports pending one-shot timers on a fake clock (idle hosts must report zero).
func (h *Host) Armed() int {
	if fc, ok := h.clock.(*FakeClock); ok {
		return fc.Pending()
	}
	return 0
}

type capture struct{ h *Host }

func (c *capture) Name() string                                      { return "devhost-capture" }
func (c *capture) Migrations() []lockers.Migration                   { return nil }
func (c *capture) Register(lockers.Registrar) error                  { return nil }
func (c *capture) Stop(context.Context) error                        { return nil }
func (c *capture) Start(_ context.Context, d lockers.HostDeps) error { c.h.deps = d; return nil }
