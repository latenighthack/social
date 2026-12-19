package devhost

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/latenighthack/lockers/go/lockers"
	"github.com/latenighthack/social/go/internal/host"
)

type ext struct{ deps host.HostDeps }

func (e *ext) Name() string { return "probe" }
func (e *ext) Migrations() []host.Migration {
	q := `CREATE TABLE probe(id INTEGER PRIMARY KEY)`
	return []host.Migration{{Version: 1, Name: "probe", SQL: map[host.Dialect]string{host.SQLite: q, host.Memory: q, host.Postgres: q}}}
}
func (e *ext) Register(host.Registrar) error                  { return nil }
func (e *ext) Start(_ context.Context, d host.HostDeps) error { e.deps = d; return nil }
func (e *ext) Stop(context.Context) error                     { return nil }

func TestDevhostOnRealLockersHost(t *testing.T) {
	ctx := context.Background()
	clock := NewFakeClock(time.Unix(0, 0))
	e := &ext{}
	h, err := Memory(ctx, clock, e)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Shutdown(ctx)
	boom := errors.New("boom")
	err = e.deps.DB.InTx(ctx, func(tx lockers.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO probe(id) VALUES(1)`); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("want boom, got %v", err)
	}
	var n int
	if err := h.DB().QueryRow(`SELECT COUNT(*) FROM probe`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rollback failed n=%d err=%v", n, err)
	}
	fired := make(chan struct{}, 1)
	e.deps.Wake.Subscribe("p", func(context.Context) { fired <- struct{}{} })
	e.deps.Wake.Schedule("p", clock.Now().Add(time.Minute))
	clock.Advance(time.Minute)
	select {
	case <-fired:
	case <-time.After(2 * time.Second):
		t.Fatal("scheduled wake did not fire")
	}
	if h.Armed() != 0 {
		t.Fatalf("armed=%d after firing", h.Armed())
	}
}
