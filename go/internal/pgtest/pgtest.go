// Package pgtest provides one ephemeral PostgreSQL server per test binary, so storage tests run
// their migrations and queries on PostgreSQL as well as SQLite. It uses LOGIN_TEST_PG_URL when set,
// otherwise initdb/postgres from PATH or /opt/homebrew/bin. Call Stop from TestMain.
package pgtest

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

	_ "github.com/jackc/pgx/v5/stdlib" // registers the pgx database/sql driver
)

var (
	once  sync.Once
	err   error
	admin string
	dsnOf func(db string) string
	cmd   *exec.Cmd
	dirs  []string
	n     atomic.Int32
)

// Available starts the server on first use and reports why PostgreSQL cannot be used, if it cannot.
func Available() error {
	once.Do(func() { err = start() })
	return err
}

// Skip skips t when PostgreSQL is unavailable, or fails it when LOGIN_TEST_REQUIRE_PG is set.
func Skip(t *testing.T) {
	t.Helper()
	if err := Available(); err != nil {
		if os.Getenv("LOGIN_TEST_REQUIRE_PG") != "" {
			t.Fatalf("postgres required but unavailable: %v", err)
		}
		t.Skipf("postgres unavailable: %v", err)
	}
}

func start() error {
	if u := os.Getenv("LOGIN_TEST_PG_URL"); u != "" {
		admin = u
		dsnOf = func(db string) string { return replaceDB(u, db) }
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
	root, err := os.MkdirTemp("", "social-pg-")
	if err != nil {
		return err
	}
	sock, err := os.MkdirTemp("/tmp", "scpg")
	if err != nil {
		return err
	}
	dirs = []string{root, sock}
	data := filepath.Join(root, "data")
	if out, err := exec.Command(filepath.Join(bin, "initdb"), "-D", data, "-U", "postgres", "--auth=trust", "-E", "UTF8", "--no-sync").CombinedOutput(); err != nil {
		return fmt.Errorf("initdb: %v: %s", err, out)
	}
	cmd = exec.Command(filepath.Join(bin, "postgres"), "-D", data, "-k", sock, "-c", "listen_addresses=", "-c", "fsync=off",
		"-c", "synchronous_commit=off", "-c", "full_page_writes=off", "-c", "max_connections=200")
	if err := cmd.Start(); err != nil {
		return err
	}
	dsnOf = func(db string) string {
		return fmt.Sprintf("host=%s user=postgres dbname=%s sslmode=disable", sock, db)
	}
	admin = dsnOf("postgres")
	deadline := time.Now().Add(30 * time.Second)
	for {
		db, err := sql.Open("pgx", admin)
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

// DSN creates a fresh database named after prefix, dropped when t ends, and returns its DSN.
// Available must have succeeded.
func DSN(t *testing.T, prefix string) string {
	t.Helper()
	name := fmt.Sprintf("%s_t%d_%d", prefix, os.Getpid(), n.Add(1))
	db, err := sql.Open("pgx", admin)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE DATABASE ` + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db, err := sql.Open("pgx", admin)
		if err == nil {
			_, _ = db.Exec(`DROP DATABASE IF EXISTS ` + name + ` WITH (FORCE)`)
			db.Close()
		}
	})
	return dsnOf(name)
}

// Stop shuts down a server this package started and removes its files.
func Stop() {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
		}
	}
	for _, d := range dirs {
		_ = os.RemoveAll(d)
	}
}
