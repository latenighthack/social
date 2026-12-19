package login

import (
	"strings"
	"testing"
	"time"

	loginv2 "github.com/latenighthack/social/go/gen/login/v2"
	"github.com/latenighthack/social/go/socialtest"
)

// boundPasskey creates an account on a fresh passkey and returns it.
func (h *harness) boundPasskey(name string) (*acct, *socialtest.SoftCredential, *loginv2.MethodInfo) {
	h.t.Helper()
	reg, cred := h.register(name, socialtest.CreateOptions{PRFEnabled: true})
	expect(h.t, "register", reg.Result, rNeeds)
	a := newAcct(h.t)
	c := h.create(a, reg.BindTicket, a.platformWrapper(h.t), a.prfWrapper(h.t, reg.Method.MethodId, cred.ID, prfOutput(cred)))
	expect(h.t, "create", c.Result, rOK)
	return a, cred, c.Method
}

func TestPasskeyRegistrationNegatives(t *testing.T) {
	h := newHarness(t)
	for name, c := range map[string]struct {
		o    socialtest.CreateOptions
		want loginv2.LoginResult
	}{
		"wrong origin":     {socialtest.CreateOptions{Origin: "https://evil.example"}, rUnauth},
		"wrong RP ID":      {socialtest.CreateOptions{RPID: "evil.example"}, rUnauth},
		"UV missing":       {socialtest.CreateOptions{NoUV: true}, rUnauth},
		"UP missing":       {socialtest.CreateOptions{NoUP: true}, rUnauth},
		"forged challenge": {socialtest.CreateOptions{Challenge: randomBytes(32)}, rUnauth},
		"PRF results":      {socialtest.CreateOptions{PRFResults: true}, rInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			before := h.count("login_bind_tickets")
			r, _ := h.register("Key", c.o)
			expect(t, name, r.Result, c.want)
			if h.count("login_bind_tickets") != before {
				t.Fatal("a rejected registration issued a ticket")
			}
		})
	}
	if h.count("login_passkey_ceremonies") != 0 {
		t.Fatal("rejected ceremonies were not consumed")
	}

	// Replay of a registration response: the ceremony is single-use.
	b := h.beginRegistration("Key")
	js, _, err := h.auth.Create(b.OptionsJson, socialtest.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "first", h.finishRegistration(b.CeremonyId, js).Result, rNeeds)
	expect(t, "replayed ceremony", h.finishRegistration(b.CeremonyId, js).Result, rInvalid)
	b2 := h.beginRegistration("Key")
	expect(t, "response replayed into another ceremony", h.finishRegistration(b2.CeremonyId, js).Result, rUnauth)

	// Expired ceremony.
	b = h.beginRegistration("Key")
	js, _, _ = h.auth.Create(b.OptionsJson, socialtest.CreateOptions{})
	h.advance(ceremonyTTL)
	expect(t, "expired", h.finishRegistration(b.CeremonyId, js).Result, rExpired)

	// A credential already bound to an account cannot be registered again.
	_, cred, _ := h.boundPasskey("Bound")
	b = h.beginRegistration("Again")
	js, _, _ = h.auth.Create(b.OptionsJson, socialtest.CreateOptions{Reuse: cred})
	expect(t, "already bound", h.finishRegistration(b.CeremonyId, js).Result, rBound)

	// Shape checks.
	for _, n := range []string{"", "   ", strings.Repeat("x", 65)} {
		expect(t, "display name "+n, h.beginRegistration(n).Result, rInvalid)
	}
	expect(t, "64 runes ok", h.beginRegistration(strings.Repeat("é", 64)).Result, rOK)
	b = h.beginRegistration("Key")
	expect(t, "oversized json", h.finishRegistration(b.CeremonyId, strings.Repeat(" ", maxWebAuthnJSON+1)).Result, rInvalid)
	expect(t, "not json", h.finishRegistration(b.CeremonyId, "nope").Result, rInvalid)
	ab := h.beginAssertion()
	js, _, _ = h.auth.Create(h.beginRegistration("x").OptionsJson, socialtest.CreateOptions{})
	expect(t, "assertion ceremony used for registration", h.finishRegistration(ab.CeremonyId, js).Result, rInvalid)
}

func TestPasskeyAssertionNegatives(t *testing.T) {
	h := newHarness(t)
	_, cred, method := h.boundPasskey("Phone")
	cases := map[string]struct {
		o    socialtest.GetOptions
		want loginv2.LoginResult
	}{
		"wrong origin":        {socialtest.GetOptions{Origin: "https://evil.example"}, rUnauth},
		"wrong RP ID":         {socialtest.GetOptions{RPID: "evil.example"}, rUnauth},
		"UV missing":          {socialtest.GetOptions{NoUV: true}, rUnauth},
		"UP missing":          {socialtest.GetOptions{NoUP: true}, rUnauth},
		"PRF results":         {socialtest.GetOptions{PRFResults: true}, rInvalid},
		"BE flip":             {socialtest.GetOptions{FlipBackupEligible: true}, rUnauth},
		"user handle":         {socialtest.GetOptions{UserHandle: randomBytes(32)}, rUnauth},
		"missing user handle": {socialtest.GetOptions{OmitUserHandle: true}, rUnauth},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			expect(t, name, h.assert(cred, c.o).Result, c.want)
		})
	}
	expect(t, "still works", h.assert(cred, socialtest.GetOptions{}).Result, rOK)

	// Counter regression (possible clone).
	stale := uint32(1)
	expect(t, "counter regression", h.assert(cred, socialtest.GetOptions{SignCount: &stale}).Result, rUnauth)
	zero := uint32(0)
	expect(t, "counter reset to zero", h.assert(cred, socialtest.GetOptions{SignCount: &zero}).Result, rUnauth)

	// Assertion replay: same ceremony, and the same response in a new ceremony.
	b := h.beginAssertion()
	js, err := h.auth.Get(b.OptionsJson, cred, socialtest.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "first", h.finishAssertion(b.CeremonyId, js).Result, rOK)
	expect(t, "replayed ceremony", h.finishAssertion(b.CeremonyId, js).Result, rInvalid)
	expect(t, "replayed response", h.finishAssertion(h.beginAssertion().CeremonyId, js).Result, rUnauth)

	// Unknown (never bound) credential.
	reg, loose := h.register("Unbound", socialtest.CreateOptions{})
	expect(t, "register only", reg.Result, rNeeds)
	expect(t, "unknown credential", h.assert(loose, socialtest.GetOptions{}).Result, rInvalid)

	// allowCredentials: a credential bound to another account, asserted in a ceremony targeted at
	// this one, is refused even if the client ignores the allow list.
	_, other, _ := h.boundPasskey("Other Account")
	b = h.beginAssertion(cred.ID)
	js, err = h.auth.GetIgnoringAllowList(b.OptionsJson, other, socialtest.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "credential of another account", h.finishAssertion(b.CeremonyId, js).Result, rUnauth)

	// Expired ceremony; registration ceremony used for assertion.
	b = h.beginAssertion()
	js, _ = h.auth.Get(b.OptionsJson, cred, socialtest.GetOptions{})
	h.advance(ceremonyTTL)
	expect(t, "expired", h.finishAssertion(b.CeremonyId, js).Result, rExpired)
	rb := h.beginRegistration("x")
	b = h.beginAssertion()
	js, _ = h.auth.Get(b.OptionsJson, cred, socialtest.GetOptions{})
	expect(t, "wrong ceremony type", h.finishAssertion(rb.CeremonyId, js).Result, rInvalid)

	// Begin shape checks.
	ids := make([][]byte, maxCredentialIDs+1)
	for i := range ids {
		ids[i] = randomBytes(16)
	}
	expect(t, "too many ids", h.beginAssertion(ids...).Result, rInvalid)
	expect(t, "oversized id", h.beginAssertion(make([]byte, maxCredentialID+1)).Result, rInvalid)
	_ = method
}

// PRF output in the request is rejected before parsing and nothing is persisted.
func TestPasskeyPRFOutputRejectedAndNotPersisted(t *testing.T) {
	h := newHarness(t)
	_, cred, _ := h.boundPasskey("Key")
	before := map[string]int{}
	for _, tbl := range []string{"login_methods", "login_bind_tickets", "login_wrappers", "login_accounts"} {
		before[tbl] = h.count(tbl)
	}
	var lastUsed int64
	if err := h.queryRow(`SELECT last_used_at_millis FROM login_methods WHERE kind = ?`, int64(kPasskey)).Scan(&lastUsed); err != nil {
		t.Fatal(err)
	}
	h.advance(time.Second)
	expect(t, "assertion with PRF results", h.assert(cred, socialtest.GetOptions{PRFResults: true}).Result, rInvalid)
	reg, _ := h.register("Leaky", socialtest.CreateOptions{PRFResults: true})
	expect(t, "registration with PRF results", reg.Result, rInvalid)
	for tbl, n := range before {
		if h.count(tbl) != n {
			t.Fatalf("%s changed after a PRF-bearing request", tbl)
		}
	}
	var after int64
	_ = h.queryRow(`SELECT last_used_at_millis FROM login_methods WHERE kind = ?`, int64(kPasskey)).Scan(&after)
	if after != lastUsed {
		t.Fatal("a PRF-bearing assertion touched the method")
	}
	// Case and shape variants go-webauthn would also accept.
	for _, js := range []string{
		`{"clientExtensionResults":{"PRF":{"Results":{"first":"AAAA"}}}}`,
		`{"ClientExtensionResults":{"prf":{"results":{}}}}`,
		`{"clientExtensionResults":{"prf":{"enabled":true,"eval":{}}}}`,
		`{"clientExtensionResults":{"hmacGetSecret":{"output1":"AAAA"}}}`,
		`{"clientExtensionResults":{"prf":"x"}}`,
	} {
		b := h.beginAssertion()
		expect(t, js, h.finishAssertion(b.CeremonyId, js).Result, rInvalid)
	}
}
