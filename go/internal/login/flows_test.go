package login

import (
	"bytes"
	"testing"

	loginv2 "github.com/latenighthack/social/go/gen/login/v2"
	"github.com/latenighthack/social/go/socialtest"
	"google.golang.org/protobuf/proto"
)

// assertSameKeyring checks that wk is a's one keyring and that the platform secret unlocks it.
func assertSameKeyring(t *testing.T, a *acct, want *loginv2.KeyringEnvelope, wk *loginv2.WrappedKeyring) {
	t.Helper()
	if !bytes.Equal(wk.GetAccountId(), a.id) {
		t.Fatal("login returned a different account")
	}
	if !proto.Equal(wk.GetKeyring(), want) {
		t.Fatal("login returned a different keyring")
	}
	if got := unlockPlatform(t, wk, a.platformUnlock, a.platformSecret); !bytes.Equal(got, a.privateState) {
		t.Fatal("platform secret did not unlock the returned keyring")
	}
}

func TestSocialFlows(t *testing.T) {
	for _, kind := range []loginv2.MethodKind{kApple, kGoogle} {
		t.Run(kind.String(), func(t *testing.T) {
			h := newHarness(t)
			r := h.social(kind, "sub-1")
			expect(t, "first login", r.Result, rNeeds)
			if len(r.BindTicket) != 32 || r.BindTicketExpiresInSeconds != 600 || r.Keyring != nil {
				t.Fatalf("NEEDS_BINDING shape: %v", r)
			}
			if r.Method.GetKind() != kind || len(r.Method.GetMethodId()) != 16 || r.Prefill.GetEmail() != "shared@example.com" {
				t.Fatalf("pending method/prefill: %v", r)
			}
			wantLabel := map[loginv2.MethodKind]string{kApple: "Apple", kGoogle: "Google"}[kind]
			if r.Method.GetLabel() != wantLabel {
				t.Fatalf("label %q", r.Method.GetLabel())
			}
			a := newAcct(t)
			k := a.keyring(t)
			auth := &loginv2.AccountAuthorization{BindTicketHash: sha(r.BindTicket),
				Operation: &loginv2.AccountAuthorization_CreateAccount{CreateAccount: &loginv2.CreateAccountOperation{Keyring: k, Wrappers: []*loginv2.RootWrapper{a.platformWrapper(t)}}}}
			c := h.createRaw(r.BindTicket, h.signed(a, auth))
			expect(t, "CreateAccount", c.Result, rOK)
			if !bytes.Equal(c.Method.GetMethodId(), r.Method.GetMethodId()) {
				t.Fatal("bound method id differs from the pending one")
			}

			// Return login on a "new device": same account, same keyring, unlockable with the
			// platform secret only.
			again := h.social(kind, "sub-1")
			expect(t, "return login", again.Result, rOK)
			if len(again.BindTicket) != 0 || again.Prefill != nil {
				t.Fatal("a bound social login must not carry a ticket or prefill")
			}
			assertSameKeyring(t, a, k, again.Keyring)
			if again.Method.GetLastUsedAtMillis() == 0 {
				t.Fatal("last_used not set")
			}
			if h.count("login_accounts") != 1 {
				t.Fatal("a second account appeared")
			}
		})
	}
}

// Binding a second method of every kind attaches a wrapper-free method to the same account: the
// keyring row is the same and no second archive appears.
func TestSecondMethodSharesKeyring(t *testing.T) {
	h := newHarness(t)
	a, _ := h.newAccountWith(kApple, "apple-1")
	k := h.get(a).Keyring.GetKeyring()

	g := h.social(kGoogle, "google-1")
	expect(t, "google", g.Result, rNeeds)
	expect(t, "bind google", h.bind(a, g.BindTicket, 0).Result, rOK)

	p := h.phone("+14155550101")
	expect(t, "phone", p.Result, rNeeds)
	expect(t, "bind phone", h.bind(a, p.BindTicket, 0).Result, rOK)

	reg, cred := h.register("Laptop", socialtest.CreateOptions{PRFEnabled: true})
	expect(t, "register", reg.Result, rNeeds)
	prfW := a.prfWrapper(t, reg.Method.MethodId, cred.ID, prfOutput(cred))
	expect(t, "bind passkey", h.bind(a, reg.BindTicket, a.revision, prfW).Result, rOK)

	for name, r := range map[string]*loginv2.AuthenticateResponse{
		"apple": h.social(kApple, "apple-1"), "google": h.social(kGoogle, "google-1"),
		"phone": h.phone("+14155550101"), "passkey": h.assert(cred, socialtest.GetOptions{}),
	} {
		expect(t, name, r.Result, rOK)
		assertSameKeyring(t, a, k, r.Keyring)
	}
	if h.count("login_accounts") != 1 || h.count("login_methods") != 4 {
		t.Fatalf("accounts %d methods %d", h.count("login_accounts"), h.count("login_methods"))
	}
	l := h.list(a)
	expect(t, "list", l.Result, rOK)
	if len(l.Methods) != 4 || l.KeyringRevision != 1 || l.PlatformSecretWrappers != 1 || l.PasskeyPrfWrappers != 1 {
		t.Fatalf("list: %v", l)
	}
	for _, m := range l.Methods {
		if m.Kind == kPasskey && !m.Passkey.GetHasUnlock() {
			t.Fatal("passkey has_unlock not reported")
		}
	}
}

func TestPhoneFlow(t *testing.T) {
	h := newHarness(t)
	expect(t, "start", h.startPhone("(415) 555-0123", "US"), rOK)
	code := h.sms.LastCode("+14155550123")
	if len(code) != 6 {
		t.Fatalf("code %q", code)
	}
	// The national form with a region and the + form are the same subject.
	r := h.verifyPhone("+1 415-555-0123", "", code)
	expect(t, "verify", r.Result, rNeeds)
	if r.Method.GetLabel() != "•••• 23" || r.Prefill != nil {
		t.Fatalf("phone pending method: %v", r.Method)
	}
	a := newAcct(t)
	k := a.keyring(t)
	expect(t, "create", h.create(a, r.BindTicket, a.platformWrapper(t)).Result, rOK)
	_ = k

	h.advance(phoneCooldown)
	expect(t, "start national", h.startPhone("4155550123", "us"), rOK)
	back := h.verifyPhone("4155550123", "US", h.sms.LastCode("+14155550123"))
	expect(t, "return", back.Result, rOK)
	if !bytes.Equal(back.Keyring.GetAccountId(), a.id) || unlockPlatform(t, back.Keyring, a.platformUnlock, a.platformSecret) == nil {
		t.Fatal("phone return login did not return the account's keyring")
	}
	if len(back.BindTicket) != 32 {
		t.Fatal("a bound phone login carries a (reassignment) ticket")
	}
	// The holder of the original account re-binding its own number is idempotent.
	b := h.bind(a, back.BindTicket, 0)
	expect(t, "self rebind", b.Result, rOK)
	if !bytes.Equal(b.Method.GetMethodId(), r.Method.GetMethodId()) {
		t.Fatal("self rebind should return the existing method")
	}
}

func TestPasskeyFlows(t *testing.T) {
	h := newHarness(t)
	reg, cred := h.register("  My Phone  ", socialtest.CreateOptions{PRFEnabled: true, Attestation: "packed"})
	expect(t, "register", reg.Result, rNeeds)
	if reg.Method.GetLabel() != "My Phone" || !bytes.Equal(reg.Method.GetPasskey().GetCredentialId(), cred.ID) || reg.Prefill != nil {
		t.Fatalf("pending passkey: %v", reg.Method)
	}
	a := newAcct(t)
	prf := prfOutput(cred)
	c := h.create(a, reg.BindTicket, a.platformWrapper(t), a.prfWrapper(t, reg.Method.MethodId, cred.ID, prf))
	expect(t, "create", c.Result, rOK)
	if !c.Method.GetPasskey().GetHasUnlock() {
		t.Fatal("has_unlock")
	}

	// Discoverable: one prompt, PRF on the fixed input unlocks.
	d := h.assert(cred, socialtest.GetOptions{})
	expect(t, "discoverable", d.Result, rOK)
	if got := unlockPRF(t, d.Keyring, d.Method.MethodId, d.Method.Passkey.CredentialId, prf); !bytes.Equal(got, a.privateState) {
		t.Fatal("PRF wrapper did not unlock after a discoverable assertion")
	}
	// Targeted.
	tg := h.assert(cred, socialtest.GetOptions{}, cred.ID, []byte("unknown-credential-id-123"))
	expect(t, "targeted", tg.Result, rOK)

	// A second passkey (another device) is a separate method; PRF unavailable on it.
	reg2, cred2 := h.register("Tablet", socialtest.CreateOptions{})
	expect(t, "register 2", reg2.Result, rNeeds)
	expect(t, "bind 2", h.bind(a, reg2.BindTicket, 0).Result, rOK)
	r2 := h.assert(cred2, socialtest.GetOptions{})
	expect(t, "login-only passkey", r2.Result, rOK)
	if r2.Method.Passkey.HasUnlock || unlockPRF(t, r2.Keyring, r2.Method.MethodId, cred2.ID, prfOutput(cred2)) != nil {
		t.Fatal("a passkey without a PRF wrapper must not unlock")
	}
	if unlockPlatform(t, r2.Keyring, a.platformUnlock, a.platformSecret) == nil {
		t.Fatal("another route (platform secret) should still work")
	}
	// PRF arrives later: targeted assertion then PutWrappedKeyring.
	put := h.put(a, &loginv2.PutWrappedKeyringOperation{ExpectedRevision: 1, PutWrappers: []*loginv2.RootWrapper{a.prfWrapper(t, r2.Method.MethodId, cred2.ID, prfOutput(cred2))}})
	expect(t, "put prf wrapper", put.Result, rOK)
	r3 := h.assert(cred2, socialtest.GetOptions{}, cred2.ID)
	if unlockPRF(t, r3.Keyring, r3.Method.MethodId, cred2.ID, prfOutput(cred2)) == nil {
		t.Fatal("late PRF wrapper does not unlock")
	}
}

// Synced passkeys: BE and BS set, counter always 0, the same credential used again and again
// (restore on each platform is the same credential id).
func TestSyncedPasskey(t *testing.T) {
	h := newHarness(t)
	h.auth.BackupEligible, h.auth.BackupState, h.auth.ZeroCounter = true, true, true
	reg, cred := h.register("iCloud Keychain", socialtest.CreateOptions{PRFEnabled: true})
	expect(t, "register", reg.Result, rNeeds)
	if !reg.Method.Passkey.BackupEligible || !reg.Method.Passkey.BackupState {
		t.Fatal("BE/BS not recorded")
	}
	a := newAcct(t)
	prf := prfOutput(cred)
	expect(t, "create", h.create(a, reg.BindTicket, a.prfWrapper(t, reg.Method.MethodId, cred.ID, prf)).Result, rOK)
	for _, origin := range []string{rpOrigin, androidOrigin, rpOrigin} {
		r := h.assert(cred, socialtest.GetOptions{Origin: origin})
		expect(t, "synced restore", r.Result, rOK)
		if unlockPRF(t, r.Keyring, r.Method.MethodId, cred.ID, prf) == nil {
			t.Fatal("synced restore did not unlock")
		}
	}
}
