package rooms

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/latenighthack/lockers/go/lockerstest"
	roomsv1 "github.com/latenighthack/social/go/gen/rooms/v1"
	"github.com/latenighthack/social/go/internal/devhost"
	"github.com/latenighthack/social/go/internal/host"
	"google.golang.org/protobuf/proto"
)

const apiBase = "/api/com.latenighthack.social.rooms.v1.Join/"

var (
	ok         = roomsv1.JoinResult_JOIN_RESULT_OK
	invalid    = roomsv1.JoinResult_JOIN_RESULT_INVALID_CODE
	expiredR   = roomsv1.JoinResult_JOIN_RESULT_EXPIRED
	exhausted  = roomsv1.JoinResult_JOIN_RESULT_EXHAUSTED
	notAllowed = roomsv1.JoinResult_JOIN_RESULT_NOT_ALLOWED
	unauth     = roomsv1.JoinResult_JOIN_RESULT_UNAUTHORIZED
)

var testKey = bytes.Repeat([]byte{3}, 32)

// client posts raw protobuf over the ktbuf wire.
type client struct {
	t   testing.TB
	url string
}

func (c client) call(method string, req, resp proto.Message) int {
	c.t.Helper()
	body, err := proto.Marshal(req)
	if err != nil {
		c.t.Fatal(err)
	}
	r, err := http.Post(c.url+apiBase+method, "application/proto", bytes.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	defer r.Body.Close()
	out, _ := io.ReadAll(r.Body)
	if r.StatusCode == http.StatusOK {
		if err := proto.Unmarshal(out, resp); err != nil {
			c.t.Fatal(err)
		}
	}
	if r.StatusCode != http.StatusOK {
		c.t.Logf("%s: HTTP %d %s %q", method, r.StatusCode, r.Header.Get("grpc-message"), out)
	}
	return r.StatusCode
}

func (c client) create(req *roomsv1.CreateInviteCodeRequest) *roomsv1.CreateInviteCodeResponse {
	c.t.Helper()
	r := &roomsv1.CreateInviteCodeResponse{}
	if s := c.call("CreateInviteCode", req, r); s != 200 {
		c.t.Fatalf("create: HTTP %d", s)
	}
	return r
}

func (c client) join(code *roomsv1.InviteCode, profile []byte) *roomsv1.JoinResponse {
	c.t.Helper()
	r := &roomsv1.JoinResponse{}
	if s := c.call("Join", &roomsv1.JoinRequest{Code: code, InviteeProfileId: profile}, r); s != 200 {
		c.t.Fatalf("join: HTTP %d", s)
	}
	return r
}

func (c client) revoke(code *roomsv1.InviteCode, key []byte) roomsv1.JoinResult {
	c.t.Helper()
	r := &roomsv1.RevokeInviteCodeResponse{}
	if s := c.call("RevokeInviteCode", &roomsv1.RevokeInviteCodeRequest{Code: code, GroupPrivateKey: key}, r); s != 200 {
		c.t.Fatalf("revoke: HTTP %d", s)
	}
	return r.Result
}

type env struct {
	client
	ext   *Extension
	clock *lockerstest.FakeClock
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ext, err := New(Config{MasterKey: testKey})
	if err != nil {
		t.Fatal(err)
	}
	srv := lockerstest.Start(t, lockerstest.WithExtension(ext))
	return &env{client: client{t, srv.URL}, ext: ext, clock: srv.Clock}
}

func (e *env) sql(query string, args ...any) *sqlRow {
	return &sqlRow{e.ext.svc.deps.DB.Raw().QueryRow(query, args...)}
}

type sqlRow struct {
	r interface{ Scan(...any) error }
}

func (r *sqlRow) int(t testing.TB) int64 {
	t.Helper()
	var n int64
	if err := r.r.Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

type room struct{ priv, id []byte }

func newRoom(t testing.TB) room {
	t.Helper()
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return room{k.Bytes(), append(compress(k.PublicKey()), publicKeyedMarker)}
}

func newProfile(t testing.TB) (priv, pub []byte) {
	t.Helper()
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k.Bytes(), compress(k.PublicKey())
}

func (e *env) mint(r room, p *roomsv1.CodePolicy) *roomsv1.InviteCode {
	e.t.Helper()
	res := e.create(&roomsv1.CreateInviteCodeRequest{RoomId: r.id, GroupPrivateKey: r.priv, Policy: p})
	if res.Result != ok || len(res.Code.GetValue()) != codeBytes {
		e.t.Fatalf("mint: %v", res)
	}
	return res.Code
}

// ---- ports of JoinServiceIntegrationTest ----

func TestJoinServiceIntegration(t *testing.T) {
	t.Run("create then join returns a group grant sealed to the joiner", func(t *testing.T) {
		e := newEnv(t)
		r := newRoom(t)
		profPriv, prof := newProfile(t)
		code := e.mint(r, nil)
		j := e.join(code, prof)
		if j.Result != ok || j.SealedInvite == nil {
			t.Fatalf("%v", j)
		}
		payload, err := unseal(profPriv, j.SealedInvite)
		if err != nil {
			t.Fatal(err)
		}
		inv := &roomsv1.Invite{}
		if err := proto.Unmarshal(payload, inv); err != nil {
			t.Fatal(err)
		}
		if inv.Kind != roomsv1.RoomKind_ROOM_KIND_GROUP || !bytes.Equal(inv.RoomId, r.id) || !bytes.Equal(inv.GroupPrivateKey, r.priv) {
			t.Fatalf("invite %v", inv)
		}
		// Only the joiner's key opens it.
		otherPriv, _ := newProfile(t)
		if _, err := unseal(otherPriv, j.SealedInvite); err == nil {
			t.Fatal("another profile opened the grant")
		}
	})

	t.Run("creating a code with a key that is not the room's is unauthorized", func(t *testing.T) {
		e := newEnv(t)
		r := newRoom(t)
		impostor := newRoom(t)
		res := e.create(&roomsv1.CreateInviteCodeRequest{RoomId: r.id, GroupPrivateKey: impostor.priv})
		if res.Result != unauth || res.Code != nil {
			t.Fatalf("%v", res)
		}
		if n := e.sql(`SELECT COUNT(*) FROM rooms_invite_codes`).int(t); n != 0 {
			t.Fatalf("rows stored: %d", n)
		}
	})

	t.Run("a revoked code can no longer be joined", func(t *testing.T) {
		e := newEnv(t)
		r := newRoom(t)
		_, prof := newProfile(t)
		code := e.mint(r, nil)
		if got := e.revoke(code, r.priv); got != ok {
			t.Fatal(got)
		}
		if got := e.join(code, prof).Result; got != invalid {
			t.Fatal(got)
		}
	})

	t.Run("a use-limited code is exhausted after its uses are spent", func(t *testing.T) {
		e := newEnv(t)
		r := newRoom(t)
		_, prof := newProfile(t)
		code := e.mint(r, &roomsv1.CodePolicy{MaxUses: 1})
		if got := e.join(code, prof).Result; got != ok {
			t.Fatal(got)
		}
		if got := e.join(code, prof).Result; got != exhausted {
			t.Fatal(got)
		}
	})

	t.Run("an expired code is rejected", func(t *testing.T) {
		e := newEnv(t)
		r := newRoom(t)
		_, prof := newProfile(t)
		code := e.mint(r, &roomsv1.CodePolicy{ExpiryMillis: 1}) // epoch 1ms, far in the past
		res := e.join(code, prof)
		if res.Result != expiredR || res.SealedInvite != nil {
			t.Fatalf("%v", res)
		}
	})

	t.Run("a profile-restricted code rejects any other profile", func(t *testing.T) {
		e := newEnv(t)
		r := newRoom(t)
		_, allowed := newProfile(t)
		_, other := newProfile(t)
		code := e.mint(r, &roomsv1.CodePolicy{AllowedProfileId: allowed})
		if got := e.join(code, other).Result; got != notAllowed {
			t.Fatal(got)
		}
		if got := e.join(code, allowed).Result; got != ok {
			t.Fatal(got)
		}
	})
}

// ---- ports of DurableInviteCodeStoreTest ----

type probeExt struct{}

func (probeExt) Name() string { return "probe" }
func (probeExt) Migrations() []host.Migration {
	q := `CREATE TABLE probe(id INTEGER PRIMARY KEY)`
	return []host.Migration{{Version: 1, Name: "probe", SQL: map[host.Dialect]string{host.SQLite: q, host.Memory: q, host.Postgres: q}}}
}
func (probeExt) Register(host.Registrar) error              { return nil }
func (probeExt) Start(context.Context, host.HostDeps) error { return nil }
func (probeExt) Stop(context.Context) error                 { return nil }

func openFile(t *testing.T, dsn string, clock host.Clock, key []byte, extra ...host.Extension) (*devhost.Host, *Extension, client) {
	t.Helper()
	ext, err := New(Config{MasterKey: key})
	if err != nil {
		t.Fatal(err)
	}
	h, err := devhost.Open(context.Background(), dsn, clock, append(extra, ext)...)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h.Handler())
	t.Cleanup(func() { srv.Close(); h.Shutdown(context.Background()) })
	return h, ext, client{t, srv.URL}
}

func TestDurableInviteCodeStore(t *testing.T) {
	t.Run("host can migrate an existing database to invite storage", func(t *testing.T) {
		dsn := filepath.Join(t.TempDir(), "host.db")
		clock := devhost.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		// A host that previously omitted the invite-code tables.
		old, err := devhost.Open(context.Background(), dsn, clock, probeExt{})
		if err != nil {
			t.Fatal(err)
		}
		if err := old.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		h, _, c := openFile(t, dsn, clock, testKey, probeExt{})
		r := newRoom(t)
		_, prof := newProfile(t)
		code := c.create(&roomsv1.CreateInviteCodeRequest{RoomId: r.id, GroupPrivateKey: r.priv, Policy: &roomsv1.CodePolicy{MaxUses: 1}}).Code
		if got := c.join(code, prof).Result; got != ok {
			t.Fatal(got)
		}
		var n int
		if err := h.DB().QueryRow(`SELECT COUNT(*) FROM probe`).Scan(&n); err != nil {
			t.Fatal(err) // pre-existing tables survive
		}
	})

	t.Run("encrypted code survives closing and reopening sqlite", func(t *testing.T) {
		dsn := filepath.Join(t.TempDir(), "restart.db")
		clock := devhost.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		r := newRoom(t)
		_, prof := newProfile(t)
		key := bytes.Repeat([]byte{3}, 32)

		h, _, c := openFile(t, dsn, clock, key)
		code := c.create(&roomsv1.CreateInviteCodeRequest{RoomId: r.id, GroupPrivateKey: r.priv, Policy: &roomsv1.CodePolicy{MaxUses: 1}}).Code
		// Force the WAL into the main file, then close.
		h.DB().Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		if err := h.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{dsn, dsn + "-wal"} {
			if raw, err := os.ReadFile(f); err == nil && (bytes.Contains(raw, r.priv) || bytes.Contains(raw, r.id)) {
				t.Fatalf("%s holds the room key or id in the clear", f)
			}
		}

		_, _, c2 := openFile(t, dsn, clock, key)
		if got := c2.join(code, prof).Result; got != ok {
			t.Fatalf("after restart: %v", got)
		}
		if got := c2.join(code, prof).Result; got != exhausted {
			t.Fatalf("second use: %v", got)
		}
	})

	t.Run("replacement instances share encrypted codes and one use", func(t *testing.T) {
		dsn := filepath.Join(t.TempDir(), "shared.db")
		clock := devhost.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		_, _, a := openFile(t, dsn, clock, testKey)
		_, _, b := openFile(t, dsn, clock, testKey)
		r := newRoom(t)
		_, prof := newProfile(t)
		code := a.create(&roomsv1.CreateInviteCodeRequest{RoomId: r.id, GroupPrivateKey: r.priv, Policy: &roomsv1.CodePolicy{MaxUses: 1}}).Code
		var wg sync.WaitGroup
		var oks atomic.Int32
		for _, c := range []client{a, b} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if c.join(code, prof).Result == ok {
					oks.Add(1)
				}
			}()
		}
		wg.Wait()
		if oks.Load() != 1 {
			t.Fatalf("%d joins admitted, want exactly 1", oks.Load())
		}
		if got := a.revoke(code, r.priv); got != ok {
			t.Fatal(got)
		}
		if got := b.join(code, prof).Result; got != invalid {
			t.Fatalf("other instance still sees revoked code: %v", got)
		}
	})

	t.Run("records written under another master key are not readable", func(t *testing.T) {
		dsn := filepath.Join(t.TempDir(), "keys.db")
		clock := devhost.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		r := newRoom(t)
		_, prof := newProfile(t)
		_, _, a := openFile(t, dsn, clock, testKey)
		code := a.create(&roomsv1.CreateInviteCodeRequest{RoomId: r.id, GroupPrivateKey: r.priv}).Code
		_, _, b := openFile(t, dsn, clock, bytes.Repeat([]byte{9}, 32))
		if s := b.call("Join", &roomsv1.JoinRequest{Code: code, InviteeProfileId: prof}, &roomsv1.JoinResponse{}); s == 200 {
			t.Fatal("join succeeded under the wrong master key")
		}
	})
}

// ---- behaviours pinned from the Kotlin implementation ----

func TestRedemptionSemantics(t *testing.T) {
	t.Run("the same joiner retrying spends another use, as in Kotlin", func(t *testing.T) {
		e := newEnv(t)
		r := newRoom(t)
		_, prof := newProfile(t)
		code := e.mint(r, &roomsv1.CodePolicy{MaxUses: 2})
		for i, want := range []roomsv1.JoinResult{ok, ok, exhausted} {
			if got := e.join(code, prof).Result; got != want {
				t.Fatalf("join %d: %v want %v", i, got, want)
			}
		}
		if n := e.sql(`SELECT COUNT(*) FROM rooms_invite_code_uses`).int(t); n != 2 {
			t.Fatalf("ledger rows %d", n)
		}
	})

	t.Run("a malformed profile key is rejected without burning a use", func(t *testing.T) {
		e := newEnv(t)
		r := newRoom(t)
		_, prof := newProfile(t)
		code := e.mint(r, &roomsv1.CodePolicy{MaxUses: 1})
		for _, bad := range [][]byte{nil, {1, 2, 3}, bytes.Repeat([]byte{5}, 33)} {
			if got := e.join(code, bad).Result; got != notAllowed {
				t.Fatalf("%x: %v", bad, got)
			}
		}
		if n := e.sql(`SELECT COUNT(*) FROM rooms_invite_code_uses`).int(t); n != 0 {
			t.Fatalf("ledger rows %d", n)
		}
		if got := e.join(code, prof).Result; got != ok {
			t.Fatal(got)
		}
	})

	t.Run("a profile mismatch does not burn a use", func(t *testing.T) {
		e := newEnv(t)
		_, allowed := newProfile(t)
		_, other := newProfile(t)
		code := e.mint(newRoom(t), &roomsv1.CodePolicy{MaxUses: 1, AllowedProfileId: allowed})
		e.join(code, other)
		if got := e.join(code, allowed).Result; got != ok {
			t.Fatal(got)
		}
	})

	t.Run("exhaustion is checked after the profile and seal checks", func(t *testing.T) {
		e := newEnv(t)
		_, prof := newProfile(t)
		code := e.mint(newRoom(t), &roomsv1.CodePolicy{MaxUses: 1})
		e.join(code, prof)
		if got := e.join(code, []byte{1}).Result; got != notAllowed {
			t.Fatalf("bad key on exhausted code: %v", got)
		}
		if got := e.join(code, prof).Result; got != exhausted {
			t.Fatal(got)
		}
	})

	t.Run("an unlimited code never spends or records uses", func(t *testing.T) {
		e := newEnv(t)
		_, prof := newProfile(t)
		code := e.mint(newRoom(t), nil)
		for range 5 {
			if got := e.join(code, prof).Result; got != ok {
				t.Fatal(got)
			}
		}
		if n := e.sql(`SELECT COUNT(*) FROM rooms_invite_code_uses`).int(t); n != 0 {
			t.Fatalf("ledger rows %d", n)
		}
	})

	t.Run("a negative max_uses is always exhausted", func(t *testing.T) {
		e := newEnv(t)
		_, prof := newProfile(t)
		code := e.mint(newRoom(t), &roomsv1.CodePolicy{MaxUses: -1})
		if got := e.join(code, prof).Result; got != exhausted {
			t.Fatal(got)
		}
	})

	t.Run("expiry is checked lazily against the clock and arms no timers", func(t *testing.T) {
		e := newEnv(t)
		_, prof := newProfile(t)
		exp := e.clock.Now().Add(time.Hour).UnixMilli()
		code := e.mint(newRoom(t), &roomsv1.CodePolicy{ExpiryMillis: exp})
		if got := e.join(code, prof).Result; got != ok {
			t.Fatal(got)
		}
		e.clock.Advance(time.Hour - time.Millisecond)
		if got := e.join(code, prof).Result; got != ok {
			t.Fatal(got)
		}
		e.clock.Advance(time.Millisecond) // now == expiry: expired (expiry <= now)
		if got := e.join(code, prof).Result; got != expiredR {
			t.Fatal(got)
		}
		if p := e.clock.Pending(); p != 0 {
			t.Fatalf("%d timers armed", p)
		}
	})

	t.Run("an expired code cannot be revoked (durable store reads it as absent)", func(t *testing.T) {
		e := newEnv(t)
		r := newRoom(t)
		code := e.mint(r, &roomsv1.CodePolicy{ExpiryMillis: 1})
		if got := e.revoke(code, r.priv); got != invalid {
			t.Fatal(got)
		}
	})

	t.Run("missing or unknown codes are invalid", func(t *testing.T) {
		e := newEnv(t)
		_, prof := newProfile(t)
		r := newRoom(t)
		if got := e.join(nil, prof).Result; got != invalid {
			t.Fatal(got)
		}
		if got := e.join(&roomsv1.InviteCode{}, prof).Result; got != invalid {
			t.Fatal(got)
		}
		if got := e.join(&roomsv1.InviteCode{Value: []byte("nope")}, prof).Result; got != invalid {
			t.Fatal(got)
		}
		if got := e.revoke(nil, r.priv); got != invalid {
			t.Fatal(got)
		}
		if got := e.revoke(&roomsv1.InviteCode{Value: []byte("nope")}, r.priv); got != invalid {
			t.Fatal(got)
		}
	})

	t.Run("revoking with a key from another room is unauthorized and leaves the code usable", func(t *testing.T) {
		e := newEnv(t)
		r, other := newRoom(t), newRoom(t)
		_, prof := newProfile(t)
		code := e.mint(r, nil)
		if got := e.revoke(code, other.priv); got != unauth {
			t.Fatal(got)
		}
		if got := e.revoke(code, nil); got != unauth {
			t.Fatal(got)
		}
		if got := e.join(code, prof).Result; got != ok {
			t.Fatal(got)
		}
	})

	t.Run("revoke removes the code and its use ledger", func(t *testing.T) {
		e := newEnv(t)
		r := newRoom(t)
		_, prof := newProfile(t)
		code := e.mint(r, &roomsv1.CodePolicy{MaxUses: 3})
		e.join(code, prof)
		if got := e.revoke(code, r.priv); got != ok {
			t.Fatal(got)
		}
		if got := e.revoke(code, r.priv); got != invalid {
			t.Fatalf("second revoke: %v", got)
		}
		if n := e.sql(`SELECT COUNT(*) FROM rooms_invite_codes`).int(t) + e.sql(`SELECT COUNT(*) FROM rooms_invite_code_uses`).int(t); n != 0 {
			t.Fatalf("rows left: %d", n)
		}
	})

	t.Run("stored records hold no plaintext key material and codes are distinct", func(t *testing.T) {
		e := newEnv(t)
		r := newRoom(t)
		a, b := e.mint(r, nil), e.mint(r, nil)
		if bytes.Equal(a.Value, b.Value) {
			t.Fatal("duplicate codes")
		}
		rows, err := e.ext.svc.deps.DB.Raw().Query(`SELECT lookup_key, ciphertext FROM rooms_invite_codes`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			var id, ct []byte
			rows.Scan(&id, &ct)
			n++
			if bytes.Contains(ct, r.priv) || bytes.Contains(ct, r.id) || bytes.Equal(id, a.Value) || bytes.Equal(id, b.Value) {
				t.Fatal("plaintext leak")
			}
		}
		if n != 2 {
			t.Fatalf("rows %d", n)
		}
	})

	t.Run("the use ledger primary key rejects a double spend in SQL", func(t *testing.T) {
		e := newEnv(t)
		_, prof := newProfile(t)
		code := e.mint(newRoom(t), &roomsv1.CodePolicy{MaxUses: 2})
		e.join(code, prof)
		_, err := e.ext.svc.deps.DB.Raw().Exec(`INSERT INTO rooms_invite_code_uses(lookup_key, use_seq, used_at_millis) VALUES(?, 1, 0)`, lookupKey(code.Value))
		if err == nil {
			t.Fatal("duplicate use_seq accepted")
		}
		if _, err := e.ext.svc.deps.DB.Raw().Exec(`INSERT INTO rooms_invite_codes(lookup_key, ciphertext) VALUES(?, x'00')`, lookupKey(code.Value)); err == nil {
			t.Fatal("duplicate code accepted")
		}
	})
}

func TestConfig(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("missing key accepted outside development mode")
	}
	if _, err := New(Config{MasterKey: make([]byte, 16)}); err == nil {
		t.Fatal("short key accepted")
	}
	dev, err := New(Config{DevelopmentMode: true})
	if err != nil || !bytes.Equal(dev.masterKey, bytes.Repeat([]byte{0x52}, 32)) {
		t.Fatalf("dev default: %v", err)
	}
	// An explicit key wins over the development default.
	k, err := New(Config{DevelopmentMode: true, MasterKey: testKey})
	if err != nil || !bytes.Equal(k.masterKey, testKey) {
		t.Fatal("explicit key ignored")
	}
	env := map[string]string{"ROOMS_DEVELOPMENT_MODE": "TRUE", "ROOMS_MASTER_KEY": "AwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwMDAwM="}
	cfg, err := ConfigFromEnv(func(k string) string { return env[k] })
	if err != nil || !cfg.DevelopmentMode || !bytes.Equal(cfg.MasterKey, testKey) {
		t.Fatalf("%v %v", cfg, err)
	}
	if _, err := ConfigFromEnv(func(string) string { return "!!" }); err == nil {
		t.Fatal("bad base64 accepted")
	}
	if got, _ := ConfigFromEnv(func(string) string { return "" }); got.DevelopmentMode || got.MasterKey != nil {
		t.Fatal("empty env produced config")
	}
	ms := (&Extension{}).Migrations()
	if len(ms) != 1 || ms[0].SQL[host.SQLite] == "" || ms[0].SQL[host.Postgres] == "" {
		t.Fatal("migrations must cover sqlite and postgres")
	}
}

// ---- concurrency ----

func TestConcurrentJoinsAdmitExactlyMaxUses(t *testing.T) {
	for _, tc := range []struct{ n, k int }{{40, 5}, {16, 1}, {10, 10}, {8, 20}} {
		e := newEnv(t)
		_, prof := newProfile(t)
		code := e.mint(newRoom(t), &roomsv1.CodePolicy{MaxUses: int64(tc.k)})
		var wg sync.WaitGroup
		var admitted, spent atomic.Int32
		for range tc.n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				switch e.join(code, prof).Result {
				case ok:
					admitted.Add(1)
				case exhausted:
					spent.Add(1)
				default:
					t.Error("unexpected result")
				}
			}()
		}
		wg.Wait()
		want := min(tc.n, tc.k)
		if int(admitted.Load()) != want || int(admitted.Load()+spent.Load()) != tc.n {
			t.Fatalf("n=%d k=%d: admitted %d exhausted %d", tc.n, tc.k, admitted.Load(), spent.Load())
		}
		if n := e.sql(`SELECT COUNT(*) FROM rooms_invite_code_uses`).int(t); int(n) != want {
			t.Fatalf("ledger %d want %d", n, want)
		}
	}
}

func TestRevokeRacingJoin(t *testing.T) {
	for i := range 25 {
		e := newEnv(t)
		r := newRoom(t)
		_, prof := newProfile(t)
		code := e.mint(r, &roomsv1.CodePolicy{MaxUses: 100})
		const joiners = 8
		results := make(chan roomsv1.JoinResult, joiners)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range joiners {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				results <- e.join(code, prof).Result
			}()
		}
		var revoked roomsv1.JoinResult
		wg.Add(1)
		go func() { defer wg.Done(); <-start; revoked = e.revoke(code, r.priv) }()
		close(start)
		wg.Wait()
		close(results)
		if revoked != ok {
			t.Fatalf("iter %d: revoke %v", i, revoked)
		}
		for res := range results {
			if res != ok && res != invalid {
				t.Fatalf("iter %d: join %v", i, res)
			}
		}
		// Once revoke has returned, no join may succeed.
		if got := e.join(code, prof).Result; got != invalid {
			t.Fatalf("iter %d: join after revoke %v", i, got)
		}
		if n := e.sql(`SELECT COUNT(*) FROM rooms_invite_codes`).int(t) + e.sql(`SELECT COUNT(*) FROM rooms_invite_code_uses`).int(t); n != 0 {
			t.Fatalf("iter %d: rows left %d", i, n)
		}
	}
}
