// Command socialtestd boots a Lockers host with the registered Social extensions for large tests
// (for example KMP JVM tests that launch it as a subprocess). It prints "READY <addr>" on stdout
// once the public listener is accepting connections and shuts down cleanly on SIGTERM/SIGINT.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/latenighthack/lockers/go/lockers"
)

// register lists the Social extensions this binary serves. Feature branches append one line each:
//
//	return []lockers.Extension{
//		login.New(...),
//	}
func register() []lockers.Extension {
	return []lockers.Extension{}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, register()); err != nil {
		fmt.Fprintln(os.Stderr, "socialtestd:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout io.Writer, exts []lockers.Extension) error {
	fs := flag.NewFlagSet("socialtestd", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:0", "public listen address (port 0 picks a free port)")
	privAddr := fs.String("privileged-addr", "", "optional privileged (admin/peer) listen address")
	dsn := fs.String("sqlite", "", "SQLite path; empty keeps all state in memory")
	admin := fs.String("admin-token", "test-admin", "x-admin-token for privileged services")
	peer := fs.String("peer-token", "test-peer", "x-lockers-peer-token for privileged services")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg := lockers.Config{Storage: lockers.StorageMemory, AdminToken: *admin, PeerToken: *peer}
	if *dsn != "" {
		cfg.Storage, cfg.DSN = lockers.StorageSQLite, *dsn
	}
	host, err := lockers.New(cfg)
	if err != nil {
		return err
	}
	for _, e := range exts {
		if err := host.Register(e); err != nil {
			return err
		}
	}
	if err := host.Open(ctx); err != nil {
		return err
	}
	pub, err := net.Listen("tcp", *addr)
	if err != nil {
		_ = host.Shutdown(context.Background())
		return err
	}
	servers := []*http.Server{{Handler: host.Handler()}}
	listeners := []net.Listener{pub}
	if *privAddr != "" {
		priv, err := net.Listen("tcp", *privAddr)
		if err != nil {
			pub.Close()
			_ = host.Shutdown(context.Background())
			return err
		}
		servers = append(servers, &http.Server{Handler: host.PrivilegedHandler()})
		listeners = append(listeners, priv)
	}
	serveErr := make(chan error, len(servers))
	for i, s := range servers {
		go func() { serveErr <- s.Serve(listeners[i]) }()
	}
	fmt.Fprintf(stdout, "READY %s\n", pub.Addr())

	var result error
	select {
	case <-ctx.Done():
	case result = <-serveErr:
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, s := range servers {
		if err := s.Shutdown(shutdownCtx); err != nil && result == nil {
			result = err
		}
	}
	if err := host.Shutdown(shutdownCtx); err != nil && result == nil {
		result = err
	}
	if errors.Is(result, http.ErrServerClosed) {
		result = nil
	}
	return result
}
