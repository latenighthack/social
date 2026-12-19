package devhost

import (
	"context"
	"sync"
	"time"

	"github.com/latenighthack/social/go/internal/host"
)

// Scheduler implements host.WorkScheduler with one-shot deadlines only: at most one timer per
// partition, armed for the earliest due time, and nothing armed when nothing is scheduled.
// WakeAfterCommit wakes immediately (the devhost commits before returning to callers).
type Scheduler struct {
	clock  host.Clock
	mu     sync.Mutex
	subs   map[string][]func(context.Context)
	due    map[string]time.Time
	timers map[string]*time.Timer
	ctx    context.Context
	cancel context.CancelFunc
	Wakes  int // number of handler invocations; tests assert idleness with it
}

func NewScheduler(clock host.Clock) *Scheduler {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Scheduler{clock: clock, subs: map[string][]func(context.Context){}, due: map[string]time.Time{}, timers: map[string]*time.Timer{}, ctx: ctx, cancel: cancel}
	if fc, ok := clock.(*FakeClock); ok {
		fc.onAdvance(s.fireDue)
	}
	return s
}

func (s *Scheduler) Subscribe(partition string, fn func(ctx context.Context)) {
	s.mu.Lock()
	s.subs[partition] = append(s.subs[partition], fn)
	s.mu.Unlock()
}

func (s *Scheduler) Schedule(partition string, due time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.due[partition]; ok && !due.Before(cur) {
		return
	}
	s.due[partition] = due
	if t := s.timers[partition]; t != nil {
		t.Stop()
		delete(s.timers, partition)
	}
	if _, fake := s.clock.(*FakeClock); fake {
		return // fired by FakeClock.Advance
	}
	d := due.Sub(s.clock.Now())
	if d < 0 {
		d = 0
	}
	s.timers[partition] = time.AfterFunc(d, func() { s.fire(partition) })
}

func (s *Scheduler) WakeAfterCommit(_ host.Tx, partition string) {
	go s.run(partition)
}

func (s *Scheduler) fireDue() {
	now := s.clock.Now()
	s.mu.Lock()
	var ready []string
	for p, d := range s.due {
		if !d.After(now) {
			ready = append(ready, p)
		}
	}
	s.mu.Unlock()
	for _, p := range ready {
		s.fire(p)
	}
}

func (s *Scheduler) fire(partition string) {
	s.mu.Lock()
	delete(s.due, partition)
	delete(s.timers, partition)
	s.mu.Unlock()
	s.run(partition)
}

func (s *Scheduler) run(partition string) {
	s.mu.Lock()
	fns := append([]func(context.Context){}, s.subs[partition]...)
	s.Wakes += len(fns)
	s.mu.Unlock()
	for _, fn := range fns {
		fn(s.ctx)
	}
}

// Armed reports how many one-shot deadlines are pending (idle hosts must report zero).
func (s *Scheduler) Armed() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.due) }

func (s *Scheduler) Close() {
	s.cancel()
	s.mu.Lock()
	for _, t := range s.timers {
		t.Stop()
	}
	s.mu.Unlock()
}
