package login

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	loginv2 "github.com/latenighthack/social/go/gen/login/v2"
	"github.com/latenighthack/social/go/internal/host"
	"github.com/latenighthack/social/go/internal/login/oidc"
	"github.com/latenighthack/social/go/internal/login/passkey"
	"github.com/latenighthack/social/go/internal/login/phone"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Lifetimes and limits from docs/go/login-v2.md.
const (
	nonceTTL          = 5 * time.Minute
	ticketTTL         = 10 * time.Minute
	ceremonyTTL       = 5 * time.Minute
	phoneCodeTTL      = 10 * time.Minute
	phoneCooldown     = 60 * time.Second
	phoneSendWindow   = 24 * time.Hour
	phoneSendsPerWin  = 5
	phoneAttempts     = 5
	rateWindow        = time.Minute
	maxMethods        = 20
	maxWrappers       = 32
	maxIDToken        = 16 << 10
	maxOIDCNonce      = 128
	maxWebAuthnJSON   = 64 << 10
	maxAuthorization  = 256 << 10
	maxKeyring        = 64 << 10
	minKeyring        = 28
	wrapperCiphertext = 60
	maxKekHint        = 32
	maxCredentialIDs  = 16
	maxCredentialID   = 1023
	minCredentialID   = 16
	maxTicket         = 64
	maxCeremonyID     = 64
	maxPhoneCode      = 16
	lookupIDSize      = 32

	// recoveryAttempts caps RecoverWithCode per lookup id per rate window, counted whether or not
	// the lookup id is bound, so the limit reveals nothing. The global budget caps all callers.
	recoveryAttempts = 5
	recoveryLabel    = "Recovery code"

	// gcGrace keeps expired rows readable for a minute (so a slightly late request still gets
	// EXPIRED rather than INVALID) before the one-shot cleanup removes them.
	gcGrace     = time.Minute
	gcPartition = "login.gc"
)

// service implements loginv2.LoginServer.
type service struct {
	loginv2.UnimplementedLoginServer

	cfg  Config
	log  *slog.Logger
	oidc map[loginv2.MethodKind]*oidc.Verifier
	sms  phone.Sender
	rp   *passkey.RP

	mu      sync.Mutex
	deps    host.HostDeps
	bound   bool
	unsubGC func()
	sched   host.WorkScheduler
}

func (s *service) start(ctx context.Context, deps host.HostDeps) error {
	s.mu.Lock()
	s.deps, s.bound = deps, true
	sched, recoverHere := host.OwnedScheduler(deps)
	s.sched = sched
	s.unsubGC = sched.Subscribe(gcPartition, s.gc)
	s.mu.Unlock()
	if !recoverHere {
		return nil // the partition owner runs gc as recovery on acquisition
	}
	// Re-arm cleanup for rows left by an earlier process.
	return s.armGC(ctx)
}

func (s *service) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unsubGC != nil {
		s.unsubGC()
		s.unsubGC = nil
	}
}

func (s *service) ready() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.bound {
		return status.Error(codes.Unavailable, "login extension not started")
	}
	return nil
}

func (s *service) now() time.Time {
	s.mu.Lock()
	c := s.deps.Clock
	s.mu.Unlock()
	if c == nil {
		return time.Now()
	}
	return c.Now()
}

func (s *service) nowMillis() int64 { return s.now().UnixMilli() }

func (s *service) count(op string, r loginv2.LoginResult) {
	if s.deps.Metrics != nil {
		s.deps.Metrics.Inc("login."+op, "result", r.String())
	}
}

// internal logs an unexpected failure by operation and error type only.
func (s *service) internal(op string, err error) error {
	s.log.Error("login: internal error", "op", op, "error_type", errorType(err))
	return status.Error(codes.Internal, "login: internal error")
}

func errorType(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) {
		return "context.Canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "context.DeadlineExceeded"
	}
	return fmt.Sprintf("%T", err)
}

// q rewrites ? placeholders to $n on Postgres.
func (s *service) q(query string) string {
	if s.deps.Dialect != host.Postgres {
		return query
	}
	var b strings.Builder
	n := 0
	for _, r := range query {
		if r == '?' {
			n++
			b.WriteString("$" + strconv.Itoa(n))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// forUpdate locks the selected row on Postgres. SQLite's single writer serializes instead.
func (s *service) forUpdate() string {
	if s.deps.Dialect == host.Postgres {
		return " FOR UPDATE"
	}
	return ""
}

// rollback carries a result out of a transaction that must not commit.
type rollback struct{ result loginv2.LoginResult }

func (rollback) Error() string { return "login: rolled back" }

// inTx runs fn in one host transaction. The host may re-run fn on a serialization retry, so fn
// has no effects outside the transaction; those go through afterCommit.
func (s *service) inTx(ctx context.Context, fn func(host.Tx) error) error {
	return s.deps.DB.InTx(ctx, fn)
}

// afterCommit runs f once tx commits (never if it rolls back).
func afterCommit(tx host.Tx, f func()) {
	if st, ok := tx.(host.SQLTx); ok {
		st.AfterCommit(f)
		return
	}
	f()
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return b
}

func sha(b []byte) []byte {
	sum := sha256.Sum256(b)
	return sum[:]
}

// ---- rate limits (§5.11) ------------------------------------------------------------------------

var globalBucket = []byte("global")

func accountBucket(accountID []byte) []byte { return append([]byte("account:"), sha(accountID)...) }

// recoveryBucket keys a lookup id's attempts by its keyed identifier, never the raw lookup id.
func recoveryBucket(subject []byte) []byte { return append([]byte("recovery:"), subject...) }

// allow counts one request in bucket's fixed one-minute window and reports whether it is within
// limit. The counter row is upserted atomically, so replicas share it.
func (s *service) allow(ctx context.Context, tx host.Tx, bucket []byte, limit int) (bool, error) {
	now := s.nowMillis()
	win := rateWindow.Milliseconds()
	var n, started int64
	err := tx.QueryRowContext(ctx, s.q(`
INSERT INTO login_rate_limits(bucket, window_started_at_millis, count) VALUES(?, ?, 1)
ON CONFLICT(bucket) DO UPDATE SET
  count = CASE WHEN login_rate_limits.window_started_at_millis + ? <= excluded.window_started_at_millis THEN 1 ELSE login_rate_limits.count + 1 END,
  window_started_at_millis = CASE WHEN login_rate_limits.window_started_at_millis + ? <= excluded.window_started_at_millis THEN excluded.window_started_at_millis ELSE login_rate_limits.window_started_at_millis END
RETURNING count, window_started_at_millis`), bucket, now, win, win).Scan(&n, &started)
	if err != nil {
		return false, err
	}
	if n == 1 {
		afterCommit(tx, func() { s.scheduleGC(started + win) })
	}
	return n <= int64(limit), nil
}

func (s *service) allowGlobal(ctx context.Context, tx host.Tx) (bool, error) {
	return s.allow(ctx, tx, globalBucket, s.cfg.GlobalBudgetPerMinute)
}

// ---- cleanup -----------------------------------------------------------------------------------

// scheduleGC arms the one-shot cleanup for a row that expires at expiryMillis. The scheduler keeps
// only the earliest pending deadline.
func (s *service) scheduleGC(expiryMillis int64) {
	s.sched.Schedule(gcPartition, time.UnixMilli(expiryMillis).Add(gcGrace))
}

// gcTables lists every table with an expiry, and the column holding its deadline.
var gcTables = []struct{ table, deadline string }{
	{"login_nonces", "expiry_millis"},
	{"login_bind_tickets", "expiry_millis"},
	{"login_passkey_ceremonies", "expiry_millis"},
	{"login_rate_limits", "window_started_at_millis + " + strconv.FormatInt(rateWindow.Milliseconds(), 10)},
	// A phone row carries both the live code and the per-number send window; it may go only once
	// both are over.
	{"login_phone_challenges", "CASE WHEN expiry_millis > send_window_started_at_millis + " + strconv.FormatInt(phoneSendWindow.Milliseconds(), 10) +
		" THEN expiry_millis ELSE send_window_started_at_millis + " + strconv.FormatInt(phoneSendWindow.Milliseconds(), 10) + " END"},
}

// gc deletes rows whose deadline passed more than gcGrace ago and re-arms at the next deadline.
func (s *service) gc(ctx context.Context) {
	cutoff := s.now().Add(-gcGrace).UnixMilli()
	err := s.inTx(ctx, func(tx host.Tx) error {
		for _, t := range gcTables {
			if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM `+t.table+` WHERE `+t.deadline+` <= ?`), cutoff); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		s.log.Warn("login: cleanup failed", "error_type", errorType(err))
		// Try again later rather than spinning on a deadline that has already passed.
		s.sched.Schedule(gcPartition, s.now().Add(gcGrace))
		return
	}
	if err := s.armGC(ctx); err != nil {
		s.log.Warn("login: cleanup re-arm failed", "error_type", errorType(err))
	}
}

// armGC schedules cleanup at the earliest remaining deadline, if any.
func (s *service) armGC(ctx context.Context) error {
	var next sql.NullInt64
	for _, t := range gcTables {
		var m sql.NullInt64
		if err := s.deps.DB.Raw().QueryRowContext(ctx, `SELECT MIN(`+t.deadline+`) FROM `+t.table).Scan(&m); err != nil {
			return err
		}
		if m.Valid && (!next.Valid || m.Int64 < next.Int64) {
			next = m
		}
	}
	if next.Valid {
		s.scheduleGC(next.Int64)
	}
	return nil
}
