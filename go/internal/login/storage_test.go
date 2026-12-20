package login

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/latenighthack/lockers/go/lockers"
	"github.com/latenighthack/lockers/go/lockerstest"
)

// The suite runs on the host's in-memory storage by default. The storage tests below re-run the
// flows and the concurrency cases on file-backed SQLite and on PostgreSQL (an ephemeral local
// server from the PostgreSQL binaries on PATH or /opt/homebrew/bin, or LOGIN_TEST_PG_URL), so both
// migrations and every query run on both dialects. Without PostgreSQL the Postgres run is skipped.

// storage, when set, is applied to every harness's host config.
var storage func(t *testing.T, c *lockers.Config)

func TestMain(m *testing.M) {
	code := m.Run()
	pg.stop()
	os.Exit(code)
}

var crossStorage = []struct {
	name string
	fn   func(*testing.T)
}{
	{"SocialFlows", TestSocialFlows},
	{"SecondMethodSharesKeyring", TestSecondMethodSharesKeyring},
	{"PhoneFlow", TestPhoneFlow},
	{"PasskeyFlows", TestPasskeyFlows},
	{"SyncedPasskey", TestSyncedPasskey},
	{"TicketRules", TestTicketRules},
	{"SubjectCollision", TestSubjectCollision},
	{"ConcurrentBindsOfOneSubject", TestConcurrentBindsOfOneSubject},
	{"ConcurrentCreateAccount", TestConcurrentCreateAccount},
	{"AuthorizationVerification", TestAuthorizationVerification},
	{"RemoveMethodRules", TestRemoveMethodRules},
	{"RemoveLastUnlockRouteAndRevocation", TestRemoveLastUnlockRouteAndRevocation},
	{"KeyringCAS", TestKeyringCAS},
	{"PhoneSendCaps", TestPhoneSendCaps},
	{"PhoneAttemptsAndCodes", TestPhoneAttemptsAndCodes},
	{"PhoneConcurrency", TestPhoneConcurrency},
	{"PhoneReassignment", TestPhoneReassignment},
	{"PhoneReassignmentRace", TestPhoneReassignmentRace},
	{"PhoneSwapRace", TestPhoneSwapRace},
	{"PhoneTakeoverRace", TestPhoneTakeoverRace},
	{"PasskeyAssertionNegatives", TestPasskeyAssertionNegatives},
	{"PasskeyPRFOutputRejectedAndNotPersisted", TestPasskeyPRFOutputRejectedAndNotPersisted},
	{"RateLimits", TestRateLimits},
	{"IdleAfterFlows", TestIdleAfterFlows},
	{"IdentifiersNotStoredInPlaintext", TestIdentifiersNotStoredInPlaintext},
	{"RecoveryCodeFlow", TestRecoveryCodeFlow},
	{"RecoveryCodeWrongCode", TestRecoveryCodeWrongCode},
	{"RecoveryCodeRegenerateAndRemove", TestRecoveryCodeRegenerateAndRemove},
	{"RecoveryCodeLastRoute", TestRecoveryCodeLastRoute},
	{"RecoveryCodeValidation", TestRecoveryCodeValidation},
	{"RecoveryCodeOnePerAccountConstraint", TestRecoveryCodeOnePerAccountConstraint},
	{"RecoveryCodeRootRotation", TestRecoveryCodeRootRotation},
	{"RecoveryCodeRateLimits", TestRecoveryCodeRateLimits},
	{"RecoveryCodeConcurrentRecoveries", TestRecoveryCodeConcurrentRecoveries},
	{"RecoveryCodeRegenerateRace", TestRecoveryCodeRegenerateRace},
	{"RecoveryCodeConcurrentSets", TestRecoveryCodeConcurrentSets},
	{"RecoveryCodeRemoveRace", TestRecoveryCodeRemoveRace},
}

func runOn(t *testing.T, s func(*testing.T, *lockers.Config)) {
	storage = s
	t.Cleanup(func() { storage = nil })
	for _, c := range crossStorage {
		t.Run(c.name, c.fn)
	}
}

func TestOnSQLiteFile(t *testing.T) {
	runOn(t, func(t *testing.T, c *lockers.Config) {
		c.Storage, c.DSN = lockers.StorageSQLite, filepath.Join(t.TempDir(), "login.db")
	})
}

func TestOnPostgres(t *testing.T) {
	if err := pg.available(); err != nil {
		if os.Getenv("LOGIN_TEST_REQUIRE_PG") != "" {
			t.Fatalf("postgres required but unavailable: %v", err)
		}
		t.Skipf("postgres unavailable: %v", err)
	}
	runOn(t, func(t *testing.T, c *lockers.Config) {
		c.Storage, c.DSN = lockers.StoragePostgres, pg.dsn(t)
	})
}

func hostStorage(t *testing.T) []lockerstest.Option {
	if storage == nil {
		return nil
	}
	s := storage
	return []lockerstest.Option{lockerstest.WithConfig(func(c *lockers.Config) { s(t, c) })}
}

// ---- ephemeral PostgreSQL -------------------------------------------------------------------------

type pgServer struct {
	once  sync.Once
	err   error
	admin string
	dsnOf func(db string) string
	cmd   *exec.Cmd
	dirs  []string
	n     atomic.Int32
}

var pg pgServer

func (p *pgServer) available() error {
	p.once.Do(func() { p.err = p.start() })
	return p.err
}

func (p *pgServer) start() error {
	if u := os.Getenv("LOGIN_TEST_PG_URL"); u != "" {
		p.admin = u
		p.dsnOf = func(db string) string { return replaceDB(u, db) }
		return nil
	}
	bin := ""
	for _, dir := range []string{"", "/opt/homebrew/bin"} {
		path := "initdb"
		if dir != "" {
			path = filepath.Join(dir, "initdb")
		}
		if found, err := exec.LookPath(path); err == nil {
			bin = filepath.Dir(found)
			break
		}
	}
	if bin == "" {
		return errors.New("initdb not found")
	}
	root, err := os.MkdirTemp("", "login-pg-")
	if err != nil {
		return err
	}
	sock, err := os.MkdirTemp("/tmp", "lgpg")
	if err != nil {
		return err
	}
	p.dirs = []string{root, sock}
	data := filepath.Join(root, "data")
	if out, err := exec.Command(filepath.Join(bin, "initdb"), "-D", data, "-U", "postgres", "--auth=trust", "-E", "UTF8", "--no-sync").CombinedOutput(); err != nil {
		return fmt.Errorf("initdb: %v: %s", err, out)
	}
	p.cmd = exec.Command(filepath.Join(bin, "postgres"), "-D", data, "-k", sock, "-c", "listen_addresses=", "-c", "fsync=off",
		"-c", "synchronous_commit=off", "-c", "full_page_writes=off", "-c", "max_connections=200")
	if err := p.cmd.Start(); err != nil {
		return err
	}
	p.dsnOf = func(db string) string {
		return fmt.Sprintf("host=%s user=postgres dbname=%s sslmode=disable", sock, db)
	}
	p.admin = p.dsnOf("postgres")
	deadline := time.Now().Add(30 * time.Second)
	for {
		db, err := sql.Open("pgx", p.admin)
		if err == nil {
			err = db.Ping()
			db.Close()
		}
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("postgres did not start: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func replaceDB(u, db string) string {
	// postgres://user:pass@host:port/db?params
	q := ""
	if i := strings.IndexByte(u, '?'); i >= 0 {
		u, q = u[:i], u[i:]
	}
	if i := strings.LastIndexByte(u, '/'); i > len("postgres://") {
		u = u[:i]
	}
	return u + "/" + db + q
}

func (p *pgServer) dsn(t *testing.T) string {
	t.Helper()
	name := fmt.Sprintf("login_t%d_%d", os.Getpid(), p.n.Add(1))
	db, err := sql.Open("pgx", p.admin)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE DATABASE ` + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db, err := sql.Open("pgx", p.admin)
		if err == nil {
			_, _ = db.Exec(`DROP DATABASE IF EXISTS ` + name + ` WITH (FORCE)`)
			db.Close()
		}
	})
	return p.dsnOf(name)
}

func (p *pgServer) stop() {
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() { _ = p.cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = p.cmd.Process.Kill()
		}
	}
	for _, d := range p.dirs {
		_ = os.RemoveAll(d)
	}
}
