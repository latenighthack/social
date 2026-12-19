// Command socialtestd boots a Lockers host with the registered Social extensions for large tests
// (for example KMP JVM tests that launch it as a subprocess). It prints "READY <addr>" on stdout
// once the public listener is accepting connections and shuts down cleanly on SIGTERM/SIGINT.
//
// -content-store=filesystem|s3 adds remote content (legacy CreateContent and RemoteAssets) under the
// "avatar" class: -content-upload=local|presigned picks the upload capability, -content-s3-fake
// runs gofakes3 in-process for s3, and -content-cdn-base-url delivers finalized objects from an
// unsigned CDN base URL in front of the store.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/latenighthack/lockers/go/lockers"
	"github.com/latenighthack/social/go/internal/login"
	"github.com/latenighthack/social/go/internal/login/passkey"
	"github.com/latenighthack/social/go/social"
	"github.com/latenighthack/social/go/socialtest"
)

// options selects what register composes. Each flag also reads an environment variable so a
// test harness can set it without changing the command line.
type options struct {
	// login enables login.v2 in development mode (SOCIALTESTD_LOGIN=1). LOGIN_* variables are
	// read as by login.ConfigFromEnv, with development mode forced on.
	login bool
	// fakeOIDC wires fake Apple and Google issuers (SOCIALTESTD_FAKE_OIDC=1). Tokens are minted
	// at POST /socialtest/oidc/{apple,google}/token.
	fakeOIDC bool
	// smsSink delivers phone codes to an in-memory sink (SOCIALTESTD_SMS_SINK=1), read at
	// GET /socialtest/sms/last?to=<e164>.
	smsSink bool
	// passkeyRPID / passkeyOrigins configure passkeys (default localhost / https://localhost).
	passkeyRPID, passkeyOrigins string
	// content selects the remote-content adapters; an empty store leaves content off.
	content contentOptions
	getenv  func(string) string
}

// register lists the Social extensions this binary serves at publicBase, plus the test-only fakes
// they need. The returned cleanup releases the fakes.
func register(ctx context.Context, o options, publicBase string) ([]lockers.Extension, func(), error) {
	var exts []lockers.Extension
	contentCleanup := func() {}
	if o.content.store != "" {
		ext, stop, err := newContent(ctx, o.content, publicBase)
		if err != nil {
			return nil, contentCleanup, err
		}
		exts, contentCleanup = append(exts, ext), stop
	}
	loginExts, loginCleanup, err := registerLogin(o)
	if err != nil {
		contentCleanup()
		return nil, func() {}, err
	}
	return append(exts, loginExts...), func() { loginCleanup(); contentCleanup() }, nil
}

// registerLogin returns login.v2 and its fakes when -login is set.
func registerLogin(o options) ([]lockers.Extension, func(), error) {
	var exts []lockers.Extension
	cleanup := func() {}
	if !o.login {
		return exts, cleanup, nil
	}
	cfg, err := login.ConfigFromEnv(func(k string) string {
		if k == "LOGIN_DEVELOPMENT_MODE" {
			return "true"
		}
		return o.getenv(k)
	})
	if err != nil {
		return nil, cleanup, err
	}
	fakes := &fakes{}
	if o.fakeOIDC {
		if fakes.apple, err = socialtest.StartIssuer(socialtest.Apple); err != nil {
			return nil, cleanup, err
		}
		if fakes.google, err = socialtest.StartIssuer(socialtest.Google); err != nil {
			fakes.apple.Close()
			return nil, cleanup, err
		}
		cleanup = func() { fakes.apple.Close(); fakes.google.Close() }
		cfg.Apple = &login.OIDCConfig{Audiences: []string{fakeAppleAudience}, JWKSURL: fakes.apple.JWKSURL()}
		cfg.Google = &login.OIDCConfig{Audiences: []string{fakeGoogleAudience}, JWKSURL: fakes.google.JWKSURL()}
	}
	if o.smsSink {
		fakes.sms = socialtest.NewSMSSink()
		cfg.Phone = &login.PhoneConfig{Sender: fakes.sms}
	}
	if cfg.Passkey == nil {
		cfg.Passkey = &passkey.Config{RPID: o.passkeyRPID, Origins: splitComma(o.passkeyOrigins)}
	}
	ext, err := login.New(cfg)
	if err != nil {
		cleanup()
		return nil, func() {}, err
	}
	exts = append(exts, ext)
	if o.fakeOIDC || o.smsSink {
		exts = append(exts, fakes)
	}
	return exts, cleanup, nil
}

const (
	fakeAppleAudience  = "socialtestd.apple"
	fakeGoogleAudience = "socialtestd.google"
)

// fakes is a test-only extension serving the fake issuers' minting and the SMS sink over HTTP.
type fakes struct {
	apple, google *socialtest.Issuer
	sms           *socialtest.SMSSink
}

func (*fakes) Name() string                                  { return "socialtestd-fakes" }
func (*fakes) Migrations() []lockers.Migration               { return nil }
func (*fakes) Start(context.Context, lockers.HostDeps) error { return nil }
func (*fakes) Stop(context.Context) error                    { return nil }

func (f *fakes) Register(r lockers.Registrar) error {
	if f.apple != nil {
		r.HTTP("POST /socialtest/oidc/{provider}/token", http.HandlerFunc(f.mint))
	}
	if f.sms != nil {
		r.HTTP("GET /socialtest/sms/last", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			_, _ = io.WriteString(w, f.sms.LastCode(req.URL.Query().Get("to")))
		}))
	}
	return nil
}

// mint answers {"sub", "nonce" (the raw server nonce), "email", "aud"?} with a signed id token.
// For Apple the nonce claim is the SHA-256 hex of the raw nonce, as the native SDK flow sends it.
func (f *fakes) mint(w http.ResponseWriter, r *http.Request) {
	var body struct{ Sub, Nonce, Email, Aud string }
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	iss, aud, nonce := f.google, fakeGoogleAudience, body.Nonce
	switch r.PathValue("provider") {
	case "apple":
		iss, aud = f.apple, fakeAppleAudience
		sum := sha256.Sum256([]byte(body.Nonce))
		nonce = hex.EncodeToString(sum[:])
	case "google":
	default:
		http.NotFound(w, r)
		return
	}
	if body.Aud != "" {
		aud = body.Aud
	}
	_, _ = io.WriteString(w, iss.Mint(socialtest.Claims{Aud: aud, Sub: body.Sub, Nonce: nonce, Email: body.Email, EmailVerified: body.Email != ""}))
}

func splitComma(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func envBool(getenv func(string) string, k string) bool {
	v := strings.ToLower(getenv(k))
	return v == "1" || v == "true"
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "socialtestd:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout io.Writer) error {
	return runWith(ctx, args, stdout, os.Getenv)
}

func runWith(ctx context.Context, args []string, stdout io.Writer, getenv func(string) string) error {
	fs := flag.NewFlagSet("socialtestd", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:0", "public listen address (port 0 picks a free port)")
	privAddr := fs.String("privileged-addr", "", "optional privileged (admin/peer) listen address")
	dsn := fs.String("sqlite", "", "SQLite path; empty keeps all state in memory")
	admin := fs.String("admin-token", "test-admin", "x-admin-token for privileged services")
	peer := fs.String("peer-token", "test-peer", "x-lockers-peer-token for privileged services")
	o := options{getenv: getenv}
	fs.BoolVar(&o.login, "login", envBool(getenv, "SOCIALTESTD_LOGIN"), "serve login.v2 in development mode")
	fs.BoolVar(&o.fakeOIDC, "fake-oidc", envBool(getenv, "SOCIALTESTD_FAKE_OIDC"), "wire fake Apple and Google issuers")
	fs.BoolVar(&o.smsSink, "sms-sink", envBool(getenv, "SOCIALTESTD_SMS_SINK"), "deliver phone codes to an in-memory sink")
	fs.StringVar(&o.passkeyRPID, "passkey-rp-id", "localhost", "passkey relying party id")
	fs.StringVar(&o.passkeyOrigins, "passkey-origins", "https://localhost", "comma-separated allowed passkey origins")
	fs.StringVar(&o.content.store, "content-store", getenv("SOCIALTESTD_CONTENT_STORE"), "serve remote content on this store: filesystem or s3 (empty: off)")
	fs.StringVar(&o.content.dir, "content-dir", "", "filesystem content root (default: a temporary directory removed on exit)")
	fs.BoolVar(&o.content.s3Fake, "content-s3-fake", envBool(getenv, "SOCIALTESTD_CONTENT_S3_FAKE"), "run an in-process S3-compatible fake (gofakes3) for -content-store=s3")
	fs.StringVar(&o.content.s3FakeAddr, "content-s3-fake-addr", "127.0.0.1:0", "listen address of the fake S3")
	fs.StringVar(&o.content.upload, "content-upload", "local", "upload capability: local (service PUT) or presigned (direct to S3)")
	fs.StringVar(&o.content.cdnBaseURL, "content-cdn-base-url", "", "deliver finalized content from this unsigned CDN base URL (by object key)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	pub, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	exts, cleanup, err := register(ctx, o, "http://"+pub.Addr().String())
	if err != nil {
		pub.Close()
		return err
	}
	defer cleanup()
	// Social's owner-only read policy, as every Social host serves it (social.Extensions).
	cfg := lockers.Config{Storage: lockers.StorageMemory, AdminToken: *admin, PeerToken: *peer, AccessPolicy: social.AccessPolicy}
	if *dsn != "" {
		cfg.Storage, cfg.DSN = lockers.StorageSQLite, *dsn
	}
	host, err := lockers.New(cfg)
	if err != nil {
		pub.Close()
		return err
	}
	for _, e := range exts {
		if err := host.Register(e); err != nil {
			pub.Close()
			return err
		}
	}
	if err := host.Open(ctx); err != nil {
		pub.Close()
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
