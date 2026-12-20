package login

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/latenighthack/lockers/go/lockers"
	"github.com/latenighthack/lockers/go/lockerstest"
	loginv2 "github.com/latenighthack/social/go/gen/login/v2"
	"github.com/latenighthack/social/go/socialtest"
)

var ephemeralTables = []string{"login_nonces", "login_bind_tickets", "login_passkey_ceremonies", "login_phone_challenges", "login_rate_limits"}

// runEverything exercises every RPC, including failure paths that log.
func runEverything(t *testing.T, h *harness) (secrets [][]byte) {
	t.Helper()
	keep := func(b ...[]byte) { secrets = append(secrets, b...) }

	// Phone first so its 24 h send window opens before the other flows finish.
	const number = "+14155550142"
	expect(t, "start", h.startPhone(number, ""), rOK)
	code := h.sms.LastCode(number)
	p := h.verifyPhone(number, "", code)
	a := newAcct(t)
	k := a.keyring(t)
	pw := a.platformWrapper(t)
	auth := &loginv2.AccountAuthorization{BindTicketHash: sha(p.BindTicket),
		Operation: &loginv2.AccountAuthorization_CreateAccount{CreateAccount: &loginv2.CreateAccountOperation{Keyring: k, Wrappers: []*loginv2.RootWrapper{pw}}}}
	sc := h.signed(a, auth)
	expect(t, "create", h.createRaw(p.BindTicket, sc).Result, rOK)
	keep([]byte(code), []byte(number), []byte(strings.TrimPrefix(number, "+")), p.BindTicket, k.Ciphertext, pw.Ciphertext, a.root, a.platformSecret, sc.Content, sc.Signatures[0].Signature)
	expect(t, "wrong code", h.verifyPhone(number, "", "999999").Result, rInvalid)

	tok, n := h.socialToken(kApple, "apple-subject-secret", nil)
	keep([]byte(tok), []byte(n), []byte("apple-subject-secret"))
	g := h.authSocial(kApple, tok, n)
	b := h.bind(a, g.BindTicket, 0)
	expect(t, "bind", b.Result, rOK)
	keep(g.BindTicket)
	expect(t, "bad token", h.authSocial(kGoogle, h.google.MintWrongKey(socialtest.Claims{Aud: googleClient, Sub: "x"}), h.nonce(pOIDC)).Result, rUnauth)

	b1 := h.beginRegistration("Device")
	js, cred, err := h.auth.Create(b1.OptionsJson, socialtest.CreateOptions{PRFEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	reg := h.finishRegistration(b1.CeremonyId, js)
	expect(t, "register", reg.Result, rNeeds)
	prf := prfOutput(cred)
	prfW := a.prfWrapper(t, reg.Method.MethodId, cred.ID, prf)
	expect(t, "bind passkey", h.bind(a, reg.BindTicket, a.revision, prfW).Result, rOK)
	keep(b1.CeremonyId, []byte(js), reg.BindTicket, prf, prfW.Ciphertext)

	// Rejections that log: bad origin, PRF output present, send failure.
	b2 := h.beginAssertion()
	bad, _ := h.auth.Get(b2.OptionsJson, cred, socialtest.GetOptions{Origin: "https://evil.example"})
	expect(t, "bad origin", h.finishAssertion(b2.CeremonyId, bad).Result, rUnauth)
	b3 := h.beginAssertion()
	leaky, _ := h.auth.Get(b3.OptionsJson, cred, socialtest.GetOptions{PRFResults: true})
	expect(t, "leaky", h.finishAssertion(b3.CeremonyId, leaky).Result, rInvalid)
	keep([]byte(bad), []byte(leaky), b2.CeremonyId, b3.CeremonyId, prfResultsIn(t, leaky))
	h.sms.Err = errors.New("gateway down")
	h.advance(phoneCooldown)
	expect(t, "send failure", h.startPhone(number, ""), rUnavailable)
	keep([]byte(h.sms.LastCode(number)))
	h.sms.Err = nil

	r := h.assert(cred, socialtest.GetOptions{})
	expect(t, "assert", r.Result, rOK)
	l := h.list(a)
	expect(t, "list", l.Result, rOK)
	a.revision = 2
	k2 := a.keyring(t)
	expect(t, "put", h.put(a, &loginv2.PutWrappedKeyringOperation{ExpectedRevision: 1, Keyring: k2}).Result, rOK)
	expect(t, "get", h.get(a).Result, rOK)
	keep(k2.Ciphertext)
	rc := newRecoveryCode(t)
	rcOp := a.recoveryOp(t, rc)
	expect(t, "set recovery code", h.setRecoveryOp(a, rcOp).Result, rOK)
	expect(t, "recover", h.recover(rc.lookupID).Result, rOK)
	expect(t, "wrong recovery code", h.recover(newRecoveryCode(t).lookupID).Result, rInvalid)
	keep(rc.secret, rc.lookupID, rcOp.Wrapper.Ciphertext)
	// Number reassignment logs an event.
	h.advance(phoneCooldown)
	expect(t, "start", h.startPhone(number, ""), rOK)
	c2 := h.sms.LastCode(number)
	moved := h.verifyPhone(number, "", c2)
	expect(t, "move", h.createWithPlatform(newAcct(t), moved.BindTicket).Result, rOK)
	keep([]byte(c2), moved.BindTicket)
	h.advance(2 * time.Minute)
	return secrets
}

func prfResultsIn(t *testing.T, js string) []byte {
	i := strings.Index(js, `"first":"`)
	if i < 0 {
		t.Fatal("no PRF output in leaky response")
	}
	rest := js[i+len(`"first":"`):]
	out, err := base64.RawURLEncoding.DecodeString(rest[:strings.Index(rest, `"`)])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// After every flow finishes and the clock moves 24 h, nothing is armed and every expiring row has
// been removed by the one-shot cleanup. There is no periodic work.
func TestIdleAfterFlows(t *testing.T) {
	h := newHarness(t)
	runEverything(t, h)
	h.advance(24 * time.Hour)
	deadline := time.Now().Add(10 * time.Second)
	for {
		left := 0
		for _, tbl := range ephemeralTables {
			left += h.count(tbl)
		}
		if h.srv.Clock.Pending() == 0 && left == 0 {
			break
		}
		if time.Now().After(deadline) {
			next, _ := h.srv.Clock.NextDeadline()
			t.Fatalf("not idle: %d timers pending (next %v, now %v), %d expiring rows left", h.srv.Clock.Pending(), next, h.srv.Clock.Now(), left)
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Durable state stays.
	if h.count("login_accounts") != 2 || h.count("login_methods") == 0 {
		t.Fatal("cleanup removed durable rows")
	}
	// A further day passes with nothing to do.
	fired := h.srv.Clock.Fired()
	h.advance(24 * time.Hour)
	if h.srv.Clock.Fired() != fired || h.srv.Clock.Pending() != 0 {
		t.Fatal("timers fired while idle")
	}
}

// Logs from the extension, the default slog logger and the standard log package never contain a
// token, code, nonce, ticket, ceremony id, credential JSON, authorization, wrapper, keyring, root,
// platform secret, PRF output, provider subject or full phone number, in raw, hex or base64 form.
func TestLogRedaction(t *testing.T) {
	var global syncBuffer
	prevSlog, prevLog := slog.Default(), log.Writer()
	slog.SetDefault(slog.New(slog.NewTextHandler(&global, &slog.HandlerOptions{Level: slog.LevelDebug})))
	log.SetOutput(&global)
	t.Cleanup(func() { slog.SetDefault(prevSlog); log.SetOutput(prevLog) })

	h := newHarness(t)
	secrets := runEverything(t, h)
	logs := h.logs.String() + global.String()
	if !strings.Contains(logs, "passkey assertion rejected") || !strings.Contains(logs, "PRF output") || !strings.Contains(logs, "sms send failed") || !strings.Contains(logs, "reassigned") {
		t.Fatalf("expected events were not logged; capture is broken:\n%s", logs)
	}
	for _, s := range secrets {
		if len(s) < 6 {
			t.Fatalf("secret too short to search for: %q", s)
		}
		for _, form := range []string{string(s), hex.EncodeToString(s), base64.StdEncoding.EncodeToString(s), base64.RawURLEncoding.EncodeToString(s), base64.RawStdEncoding.EncodeToString(s)} {
			if strings.Contains(logs, form) {
				t.Fatalf("log contains a secret (%q):\n%s", form, logs)
			}
		}
	}
	// The last two digits are the most a log may carry of a number; nothing longer than that.
	if strings.Contains(logs, "4155550142") || strings.Contains(logs, "550142") {
		t.Fatal("log contains phone digits")
	}
}

// No table stores a provider subject, phone number, recovery lookup id or other short secret in
// plaintext.
func TestIdentifiersNotStoredInPlaintext(t *testing.T) {
	h := newHarness(t)
	secrets := runEverything(t, h)
	needles := [][]byte{[]byte("apple-subject-secret"), []byte("+14155550142"), []byte("4155550142")}
	// The short secrets (codes, keys, tickets, nonces, PRF output, the recovery secret and lookup
	// id) are never stored either; the long ones include the ciphertext that is.
	for _, s := range secrets {
		if len(s) <= 43 {
			needles = append(needles, s)
		}
	}
	db := h.ext.svc.deps.DB.Raw()
	for _, tbl := range append([]string{"login_accounts", "login_methods", "login_wrappers"}, ephemeralTables...) {
		rows, err := db.Query(`SELECT * FROM ` + tbl)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			for i, v := range vals {
				var b []byte
				switch x := v.(type) {
				case []byte:
					b = x
				case string:
					b = []byte(x)
				}
				for _, n := range needles {
					if bytes.Contains(b, n) {
						t.Fatalf("%s.%s stores a plaintext identifier", tbl, cols[i])
					}
				}
			}
		}
		rows.Close()
	}
}

// Rotating the identifier key: rows found under a previous key still log in and are re-keyed, so
// the previous key can later be dropped.
func TestIdentifierKeyRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "login.db")
	onDisk := withHost(lockerstest.WithConfig(func(c *lockers.Config) { c.Storage, c.DSN = lockers.StorageSQLite, path }))
	k1, k2 := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	a := newAcct(t)
	t.Run("v1", func(t *testing.T) {
		h := newHarness(t, onDisk, withConfig(func(c *Config) { c.IdentifierKey, c.IdentifierKeyVersion = k1, 1 }))
		expect(t, "create", h.createWithPlatform(a, h.social(kApple, "rotating").BindTicket).Result, rOK)
		expect(t, "phone", h.bind(a, h.phone("+14155550133").BindTicket, 0).Result, rOK)
	})
	t.Run("v2 with v1 as previous", func(t *testing.T) {
		h := newHarness(t, onDisk, withConfig(func(c *Config) {
			c.IdentifierKey, c.IdentifierKeyVersion, c.PreviousIdentifierKeys = k2, 2, map[int][]byte{1: k1}
		}))
		h.advance(time.Hour) // the fresh fake clock restarts at the same instant
		r := h.social(kApple, "rotating")
		expect(t, "login via previous key", r.Result, rOK)
		if !bytes.Equal(r.Keyring.AccountId, a.id) {
			t.Fatal("wrong account after rotation")
		}
		var v int
		if err := h.queryRow(`SELECT subject_key_version FROM login_methods WHERE kind = ?`, int64(kApple)).Scan(&v); err != nil || v != 2 {
			t.Fatalf("not re-keyed: %d %v", v, err)
		}
		// A fresh ticket for the old-key phone binding still collides correctly.
		expect(t, "phone via previous key", h.phone("+14155550133").Result, rOK)
	})
	t.Run("v2 only", func(t *testing.T) {
		h := newHarness(t, onDisk, withConfig(func(c *Config) { c.IdentifierKey, c.IdentifierKeyVersion = k2, 2 }))
		h.advance(2 * time.Hour)
		expect(t, "re-keyed apple", h.social(kApple, "rotating").Result, rOK)
		expect(t, "re-keyed phone", h.phone("+14155550133").Result, rOK)
	})
}
