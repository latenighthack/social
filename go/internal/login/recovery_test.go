package login

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	commonv1 "github.com/latenighthack/social/go/gen/common/v1"
	loginv2 "github.com/latenighthack/social/go/gen/login/v2"
	"github.com/latenighthack/social/go/socialtest"
	"google.golang.org/protobuf/proto"
)

// ---- client side of the recovery code (docs/go/login-v2.md §2.3, §5.12) --------------------------

// recoveryCode is what the user holds: the code's 16-byte secret. The lookup id goes to the server;
// the KEK never does.
type recoveryCode struct{ secret, lookupID []byte }

func newRecoveryCode(t testing.TB) *recoveryCode {
	secret := randomBytes(16)
	return &recoveryCode{secret: secret, lookupID: derive(t, secret, nil, pae([]byte("social/login/v2/recovery-code/lookup-id")))}
}

func recoveryKEK(t testing.TB, rc *recoveryCode, account, unlock []byte, gen int32) []byte {
	return derive(t, rc.secret, nil, pae([]byte("social/login/v2/kek/recovery-code"), account, unlock, i64be(int64(gen))))
}

func (a *acct) recoveryWrapper(t testing.TB, rc *recoveryCode, unlock []byte) *loginv2.RootWrapper {
	aad := pae([]byte("social/login/v2/root-wrapper"), a.id, unlock, i64be(int64(uRecoveryCode)), i64be(int64(a.gen)), i64be(1))
	return &loginv2.RootWrapper{UnlockId: unlock, Kind: uRecoveryCode, RootGeneration: a.gen, FormatVersion: 1,
		Ciphertext: seal(t, recoveryKEK(t, rc, a.id, unlock, a.gen), aad, a.root)}
}

// unlockRecovery opens the keyring from a WrappedKeyring with the code alone (nil when it cannot).
func unlockRecovery(t testing.TB, wk *loginv2.WrappedKeyring, rc *recoveryCode) []byte {
	for _, w := range wk.GetWrappers() {
		if w.GetKind() != uRecoveryCode {
			continue
		}
		gen := w.GetRootGeneration()
		aad := pae([]byte("social/login/v2/root-wrapper"), wk.GetAccountId(), w.GetUnlockId(), i64be(int64(uRecoveryCode)), i64be(int64(gen)), i64be(1))
		if root, ok := open(recoveryKEK(t, rc, wk.GetAccountId(), w.GetUnlockId(), gen), aad, w.GetCiphertext()); ok {
			return decryptKeyring(t, wk, root)
		}
	}
	return nil
}

func (h *harness) setRecoveryOp(a *acct, op *loginv2.SetRecoveryCodeOperation) *loginv2.SetRecoveryCodeResponse {
	h.t.Helper()
	var r loginv2.SetRecoveryCodeResponse
	h.call("SetRecoveryCode", &loginv2.SetRecoveryCodeRequest{Authorization: h.proof(a, setRecoveryAuth(op))}, &r)
	return &r
}

func setRecoveryAuth(op *loginv2.SetRecoveryCodeOperation) *loginv2.AccountAuthorization {
	return &loginv2.AccountAuthorization{Operation: &loginv2.AccountAuthorization_SetRecoveryCode{SetRecoveryCode: op}}
}

func (a *acct) recoveryOp(t testing.TB, rc *recoveryCode) *loginv2.SetRecoveryCodeOperation {
	return &loginv2.SetRecoveryCodeOperation{LookupId: rc.lookupID, Wrapper: a.recoveryWrapper(t, rc, randomBytes(16)), ExpectedRevision: a.revision}
}

// setRecovery creates or replaces a's recovery code with rc.
func (h *harness) setRecovery(a *acct, rc *recoveryCode) *loginv2.SetRecoveryCodeResponse {
	h.t.Helper()
	return h.setRecoveryOp(a, a.recoveryOp(h.t, rc))
}

func (h *harness) recover(lookupID []byte) *loginv2.AuthenticateResponse {
	h.t.Helper()
	var r loginv2.AuthenticateResponse
	h.call("RecoverWithCode", &loginv2.RecoverWithCodeRequest{LookupId: lookupID}, &r)
	return &r
}

// tryRecover and trySet are for goroutines: they report instead of failing the test.
func (h *harness) tryRecover(lookupID []byte) (*loginv2.AuthenticateResponse, error) {
	var r loginv2.AuthenticateResponse
	err := h.c.Call(context.Background(), svcName+"RecoverWithCode", &loginv2.RecoverWithCodeRequest{LookupId: lookupID}, &r)
	return &r, err
}

func (h *harness) trySet(sc *commonv1.SignedContent) raceResult {
	var r loginv2.SetRecoveryCodeResponse
	err := h.c.Call(context.Background(), svcName+"SetRecoveryCode", &loginv2.SetRecoveryCodeRequest{Authorization: sc}, &r)
	return raceResult{r.Result, err}
}

// recoveryRows is the number of recovery-code methods and wrappers a holds.
func (h *harness) recoveryRows(a *acct) (methods, wrappers int) {
	h.t.Helper()
	if err := h.queryRow(`SELECT COUNT(*) FROM login_methods WHERE account_id = ? AND kind = ?`, a.id, int64(kRecoveryCode)).Scan(&methods); err != nil {
		h.t.Fatal(err)
	}
	if err := h.queryRow(`SELECT COUNT(*) FROM login_wrappers WHERE account_id = ? AND kind = ?`, a.id, int64(uRecoveryCode)).Scan(&wrappers); err != nil {
		h.t.Fatal(err)
	}
	return methods, wrappers
}

// ---- flows ---------------------------------------------------------------------------------------

// With every other method and device lost, the code alone finds the account and unlocks it, and
// the account key inside then binds a new method through the ordinary Bind flow.
func TestRecoveryCodeFlow(t *testing.T) {
	h := newHarness(t)
	a := newAcct(t)
	expect(t, "create on phone", h.createWithPlatform(a, h.phone("+14155550161").BindTicket).Result, rOK)
	rc := newRecoveryCode(t)
	set := h.setRecovery(a, rc)
	expect(t, "set", set.Result, rOK)
	if set.Method.GetKind() != kRecoveryCode || set.Method.GetLabel() != recoveryLabel || set.Method.GetPasskey() != nil {
		t.Fatalf("recovery method: %v", set.Method)
	}

	// A brand-new device: only the code.
	r := h.recover(rc.lookupID)
	expect(t, "recover", r.Result, rOK)
	if !bytes.Equal(r.Keyring.GetAccountId(), a.id) || !bytes.Equal(r.Method.GetMethodId(), set.Method.GetMethodId()) || len(r.BindTicket) != 0 {
		t.Fatal("recovery returned the wrong account or method, or a ticket")
	}
	if got := unlockRecovery(t, r.Keyring, rc); !bytes.Equal(got, a.privateState) {
		t.Fatal("the code did not unlock the keyring")
	}
	if unlockRecovery(t, r.Keyring, newRecoveryCode(t)) != nil {
		t.Fatal("another code unlocked the keyring")
	}

	// The recovered account key binds a passkey; the keyring is still the one keyring.
	reg, cred := h.register("Recovered", socialtest.CreateOptions{PRFEnabled: true})
	expect(t, "bind passkey", h.bind(a, reg.BindTicket, a.revision, a.prfWrapper(t, reg.Method.MethodId, cred.ID, prfOutput(cred))).Result, rOK)
	l := h.list(a)
	expect(t, "list", l.Result, rOK)
	if len(l.Methods) != 3 || l.RecoveryCodeWrappers != 1 || l.PasskeyPrfWrappers != 1 || l.PlatformSecretWrappers != 1 || l.KeyringRevision != 1 {
		t.Fatalf("after recovery and bind: %v", l)
	}
	if p := h.assert(cred, socialtest.GetOptions{}); p.Result != rOK || unlockPRF(t, p.Keyring, reg.Method.MethodId, cred.ID, prfOutput(cred)) == nil {
		t.Fatal("the new passkey does not unlock")
	}
	// The code keeps working until it is replaced.
	expect(t, "recover again", h.recover(rc.lookupID).Result, rOK)
}

// A wrong, unknown or malformed lookup id gets the same bare INVALID as any other failure.
func TestRecoveryCodeWrongCode(t *testing.T) {
	h := newHarness(t)
	a, _ := h.newAccountWith(kApple, "wrong-code")
	expect(t, "set", h.setRecovery(a, newRecoveryCode(t)).Result, rOK)
	want := authResult(rInvalid)
	for name, id := range map[string][]byte{
		"wrong code":     newRecoveryCode(t).lookupID,
		"short":          randomBytes(31),
		"long":           randomBytes(33),
		"empty":          nil,
		"the raw secret": newRecoveryCode(t).secret,
	} {
		if got := h.recover(id); !proto.Equal(got, want) {
			t.Fatalf("%s: %v", name, got)
		}
	}
}

// Replacing the code invalidates the old one in the same transaction; the account holds exactly
// one recovery method and wrapper throughout. Removing it follows the last-method rules.
func TestRecoveryCodeRegenerateAndRemove(t *testing.T) {
	h := newHarness(t)
	a, apple := h.newAccountWith(kApple, "regenerate")
	old := newRecoveryCode(t)
	first := h.setRecovery(a, old)
	expect(t, "set", first.Result, rOK)
	expect(t, "old works", h.recover(old.lookupID).Result, rOK)

	next := newRecoveryCode(t)
	second := h.setRecovery(a, next)
	expect(t, "regenerate", second.Result, rOK)
	expect(t, "old code after regenerate", h.recover(old.lookupID).Result, rInvalid)
	r := h.recover(next.lookupID)
	expect(t, "new code", r.Result, rOK)
	if unlockRecovery(t, r.Keyring, old) != nil || unlockRecovery(t, r.Keyring, next) == nil {
		t.Fatal("wrapper not replaced")
	}
	if m, w := h.recoveryRows(a); m != 1 || w != 1 {
		t.Fatalf("recovery rows after regenerate: %d methods, %d wrappers", m, w)
	}
	expect(t, "the old method is gone", h.remove(a, first.Method.MethodId), rNotFound)

	// Remove it: the wrapper goes with the method and the code stops working.
	expect(t, "remove the code", h.remove(a, second.Method.MethodId), rOK)
	expect(t, "removed code", h.recover(next.lookupID).Result, rInvalid)
	if m, w := h.recoveryRows(a); m != 0 || w != 0 {
		t.Fatalf("recovery rows after remove: %d methods, %d wrappers", m, w)
	}

	// The code as the account's last method.
	again := newRecoveryCode(t)
	set := h.setRecovery(a, again)
	expect(t, "set again", set.Result, rOK)
	expect(t, "remove apple", h.remove(a, apple.MethodId), rOK)
	expect(t, "the code is the last method", h.remove(a, set.Method.MethodId), rLastMethod)
	expect(t, "still recovers", h.recover(again.lookupID).Result, rOK)
}

// A code whose wrapper is the account's only unlock route cannot be removed (LAST_UNLOCK_ROUTE).
// A phone number moving away can leave the code as the account's only method (LAST_METHOD).
func TestRecoveryCodeLastRoute(t *testing.T) {
	h := newHarness(t)
	const number = "+14155550162"
	a := newAcct(t)
	expect(t, "create without wrappers", h.create(a, h.phone(number).BindTicket).Result, rOK)
	expect(t, "bind apple", h.bind(a, h.social(kApple, "last-route").BindTicket, 0).Result, rOK)
	rc := newRecoveryCode(t)
	set := h.setRecovery(a, rc)
	expect(t, "set", set.Result, rOK)
	expect(t, "the only unlock route", h.remove(a, set.Method.MethodId), rLastUnlock)

	// Phone and Apple leave; the code is all that is left.
	expect(t, "number moves", h.createWithPlatform(newAcct(t), h.phone(number).BindTicket).Result, rOK)
	l := h.list(a)
	for _, m := range l.Methods {
		if m.Kind == kApple {
			expect(t, "remove apple", h.remove(a, m.MethodId), rOK)
		}
	}
	if l = h.list(a); len(l.Methods) != 1 || l.Methods[0].Kind != kRecoveryCode {
		t.Fatalf("methods left: %v", l.Methods)
	}
	expect(t, "remove the last method", h.remove(a, set.Method.MethodId), rLastMethod)
	if got := unlockRecovery(t, h.recover(rc.lookupID).Keyring, rc); !bytes.Equal(got, a.privateState) {
		t.Fatal("the last method no longer recovers")
	}
}

func TestRecoveryCodeValidation(t *testing.T) {
	h := newHarness(t)
	a, apple := h.newAccountWith(kApple, "validation")
	rc := newRecoveryCode(t)
	bad := func(name string, want loginv2.LoginResult, mutate func(*loginv2.SetRecoveryCodeOperation)) {
		t.Helper()
		op := a.recoveryOp(t, rc)
		mutate(op)
		expect(t, name, h.setRecoveryOp(a, op).Result, want)
	}
	bad("short lookup id", rInvalid, func(op *loginv2.SetRecoveryCodeOperation) { op.LookupId = op.LookupId[:31] })
	bad("no wrapper", rInvalid, func(op *loginv2.SetRecoveryCodeOperation) { op.Wrapper = nil })
	bad("platform kind", rInvalid, func(op *loginv2.SetRecoveryCodeOperation) { op.Wrapper.Kind = uPlatform })
	bad("kek hint", rInvalid, func(op *loginv2.SetRecoveryCodeOperation) { op.Wrapper.KekHint = []byte("hint") })
	bad("wrong generation", rInvalid, func(op *loginv2.SetRecoveryCodeOperation) { op.Wrapper.RootGeneration = 2 })
	bad("short ciphertext", rInvalid, func(op *loginv2.SetRecoveryCodeOperation) { op.Wrapper.Ciphertext = op.Wrapper.Ciphertext[:59] })
	bad("short unlock id", rInvalid, func(op *loginv2.SetRecoveryCodeOperation) { op.Wrapper.UnlockId = op.Wrapper.UnlockId[:15] })
	bad("stale revision", rConflict, func(op *loginv2.SetRecoveryCodeOperation) { op.ExpectedRevision = 9 })
	bad("unlock id of the platform wrapper", rInvalid, func(op *loginv2.SetRecoveryCodeOperation) { op.Wrapper.UnlockId = a.platformUnlock })
	if m, w := h.recoveryRows(a); m != 0 || w != 0 {
		t.Fatal("a refused set left rows")
	}

	// The account key is required, with a fresh nonce.
	op := a.recoveryOp(t, rc)
	var r loginv2.SetRecoveryCodeResponse
	h.call("SetRecoveryCode", &loginv2.SetRecoveryCodeRequest{Authorization: h.signed(a, setRecoveryAuth(op))}, &r)
	expect(t, "no nonce", r.Result, rInvalid)
	forged := h.proof(a, setRecoveryAuth(op))
	forged.Signatures[0].Signature[10] ^= 1
	h.call("SetRecoveryCode", &loginv2.SetRecoveryCodeRequest{Authorization: forged}, &r)
	expect(t, "bad signature", r.Result, rUnauth)
	sc := h.proof(a, setRecoveryAuth(op))
	h.call("SetRecoveryCode", &loginv2.SetRecoveryCodeRequest{Authorization: sc}, &r)
	expect(t, "set", r.Result, rOK)
	recoveryMethod := r.Method.GetMethodId()
	h.call("SetRecoveryCode", &loginv2.SetRecoveryCodeRequest{Authorization: sc}, &r)
	expect(t, "replayed authorization", r.Result, rInvalid)
	expect(t, "unknown account", h.setRecovery(newAcct(t), newRecoveryCode(t)).Result, rUnknownAcct)

	// Another account cannot take this lookup id (and learns nothing it did not already hold).
	b, _ := h.newAccountWith(kApple, "validation-b")
	expect(t, "lookup id of another account", h.setRecovery(b, rc).Result, rInvalid)
	if r := h.recover(rc.lookupID); !bytes.Equal(r.Keyring.GetAccountId(), a.id) {
		t.Fatal("the lookup id moved")
	}
	// Nor reuse a's method id.
	op = b.recoveryOp(t, newRecoveryCode(t))
	op.Wrapper = b.recoveryWrapper(t, newRecoveryCode(t), recoveryMethod)
	expect(t, "method id of another account", h.setRecoveryOp(b, op).Result, rInvalid)

	// Recovery wrappers are not accepted where no recovery method exists.
	p := h.social(kGoogle, "validation-c")
	c := newAcct(t)
	expect(t, "recovery wrapper in CreateAccount", h.create(c, p.BindTicket, c.recoveryWrapper(t, rc, randomBytes(16))).Result, rInvalid)
	expect(t, "recovery wrapper in Bind", h.bind(a, p.BindTicket, a.revision, a.recoveryWrapper(t, rc, randomBytes(16))).Result, rInvalid)
	expect(t, "recovery wrapper for an unknown id", h.put(a, &loginv2.PutWrappedKeyringOperation{ExpectedRevision: a.revision,
		PutWrappers: []*loginv2.RootWrapper{a.recoveryWrapper(t, rc, randomBytes(16))}}).Result, rInvalid)
	expect(t, "recovery wrapper for a non-recovery method", h.put(a, &loginv2.PutWrappedKeyringOperation{ExpectedRevision: a.revision,
		PutWrappers: []*loginv2.RootWrapper{a.recoveryWrapper(t, rc, apple.MethodId)}}).Result, rInvalid)
}

// The database, not a read-then-write check, allows one recovery code per account.
func TestRecoveryCodeOnePerAccountConstraint(t *testing.T) {
	h := newHarness(t)
	a, _ := h.newAccountWith(kApple, "constraint")
	expect(t, "set", h.setRecovery(a, newRecoveryCode(t)).Result, rOK)
	_, err := h.ext.svc.deps.DB.Raw().Exec(h.ext.svc.q(`INSERT INTO login_methods(`+methodCols+`) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		randomBytes(16), a.id, int64(kRecoveryCode), randomBytes(32), 1, recoveryLabel, 0, 0, nil)
	if err == nil {
		t.Fatal("a second recovery code was inserted")
	}
}

// A root rotation drops the recovery wrapper (the client no longer holds the code); the method
// stays a login method without an unlock until the code is regenerated. While the code is at
// hand, PutWrappedKeyring may re-wrap it for its own method id.
func TestRecoveryCodeRootRotation(t *testing.T) {
	h := newHarness(t)
	a, _ := h.newAccountWith(kApple, "rotation")
	rc := newRecoveryCode(t)
	set := h.setRecovery(a, rc)
	expect(t, "set", set.Result, rOK)

	a.root, a.gen, a.revision = randomBytes(32), 2, 2
	expect(t, "rotate", h.put(a, &loginv2.PutWrappedKeyringOperation{ExpectedRevision: 1, Keyring: a.keyring(t),
		PutWrappers: []*loginv2.RootWrapper{a.platformWrapper(t)}}).Result, rOK)
	if l := h.list(a); l.RecoveryCodeWrappers != 0 || len(l.Methods) != 2 {
		t.Fatalf("after rotation: %v", l)
	}
	r := h.recover(rc.lookupID)
	expect(t, "login without unlock", r.Result, rOK)
	if unlockRecovery(t, r.Keyring, rc) != nil {
		t.Fatal("an old-generation wrapper was returned")
	}
	expect(t, "re-wrap for the method", h.put(a, &loginv2.PutWrappedKeyringOperation{ExpectedRevision: 2,
		PutWrappers: []*loginv2.RootWrapper{a.recoveryWrapper(t, rc, set.Method.MethodId)}}).Result, rOK)
	if got := unlockRecovery(t, h.recover(rc.lookupID).Keyring, rc); !bytes.Equal(got, a.privateState) {
		t.Fatal("re-wrapped code does not unlock")
	}
}

// Lookups are limited per lookup id and by the global budget; a bound and an unbound lookup id are
// limited alike, so RATE_LIMITED says nothing about either.
func TestRecoveryCodeRateLimits(t *testing.T) {
	h := newHarness(t)
	a, _ := h.newAccountWith(kApple, "limits")
	bound, unbound := newRecoveryCode(t), newRecoveryCode(t)
	expect(t, "set", h.setRecovery(a, bound).Result, rOK)
	for i := range recoveryAttempts {
		expect(t, fmt.Sprintf("bound %d", i), h.recover(bound.lookupID).Result, rOK)
		expect(t, fmt.Sprintf("unbound %d", i), h.recover(unbound.lookupID).Result, rInvalid)
	}
	if got := h.recover(bound.lookupID); !proto.Equal(got, authResult(rRateLimited)) {
		t.Fatalf("bound over the limit: %v", got)
	}
	if got := h.recover(unbound.lookupID); !proto.Equal(got, authResult(rRateLimited)) {
		t.Fatalf("unbound over the limit: %v", got)
	}
	expect(t, "other lookup ids unaffected", h.recover(newRecoveryCode(t).lookupID).Result, rInvalid)
	h.advance(rateWindow)
	expect(t, "next window", h.recover(bound.lookupID).Result, rOK)

	g := newHarness(t, withConfig(func(c *Config) { c.GlobalBudgetPerMinute = 3 }))
	for i := range 3 {
		expect(t, fmt.Sprintf("global %d", i), g.recover(newRecoveryCode(t).lookupID).Result, rInvalid)
	}
	expect(t, "global budget", g.recover(newRecoveryCode(t).lookupID).Result, rRateLimited)
}

// Under a rotated identifier key, a code set before the rotation still recovers and is re-keyed.
func TestRecoveryCodeIdentifierKeyRotation(t *testing.T) {
	h := newHarness(t)
	a, _ := h.newAccountWith(kApple, "rekey")
	rc := newRecoveryCode(t)
	expect(t, "set", h.setRecovery(a, rc).Result, rOK)
	h.ext.svc.cfg.PreviousIdentifierKeys = map[int][]byte{1: h.ext.svc.cfg.IdentifierKey}
	h.ext.svc.cfg.IdentifierKey, h.ext.svc.cfg.IdentifierKeyVersion = bytes.Repeat([]byte{9}, 32), 2
	expect(t, "recover under the previous key", h.recover(rc.lookupID).Result, rOK)
	var v int
	if err := h.queryRow(`SELECT subject_key_version FROM login_methods WHERE kind = ?`, int64(kRecoveryCode)).Scan(&v); err != nil || v != 2 {
		t.Fatalf("not re-keyed: %d %v", v, err)
	}
	h.ext.svc.cfg.PreviousIdentifierKeys = nil
	expect(t, "recover under the current key only", h.recover(rc.lookupID).Result, rOK)
}

// ---- races ---------------------------------------------------------------------------------------

// Many devices recover with one code at the same moment: every one gets the account.
func TestRecoveryCodeConcurrentRecoveries(t *testing.T) {
	h := newHarness(t)
	a, _ := h.newAccountWith(kApple, "concurrent-recover")
	rc := newRecoveryCode(t)
	expect(t, "set", h.setRecovery(a, rc).Result, rOK)
	const n = recoveryAttempts
	var fns []func() raceResult
	got := make([]*loginv2.AuthenticateResponse, n)
	for i := range n {
		fns = append(fns, func() raceResult {
			r, err := h.tryRecover(rc.lookupID)
			got[i] = r
			return raceResult{r.Result, err}
		})
	}
	for i, r := range together(fns...) {
		if r.err != nil || r.result != rOK || !bytes.Equal(got[i].Keyring.GetAccountId(), a.id) {
			t.Fatalf("recovery %d: %v %v", i, r.result, r.err)
		}
	}
	h.noInternalErrors()
}

// Regenerating races recoveries with the old code: each recovery either precedes the replacement
// (OK, the old wrapper) or follows it (INVALID), never anything else, and afterwards only the new
// code works.
func TestRecoveryCodeRegenerateRace(t *testing.T) {
	h := newHarness(t)
	a, _ := h.newAccountWith(kApple, "regenerate-race")
	for round := range 10 {
		old, next := newRecoveryCode(t), newRecoveryCode(t)
		expect(t, "set", h.setRecovery(a, old).Result, rOK)
		h.advance(rateWindow)
		sc := h.proof(a, setRecoveryAuth(a.recoveryOp(t, next)))
		var fns []func() raceResult
		fns = append(fns, func() raceResult { return h.trySet(sc) })
		for range recoveryAttempts - 1 {
			fns = append(fns, func() raceResult {
				r, err := h.tryRecover(old.lookupID)
				if err == nil && r.Result == rOK && unlockRecovery(t, r.Keyring, old) == nil {
					return raceResult{rUnauth, nil} // an OK must carry the old code's wrapper
				}
				return raceResult{r.Result, err}
			})
		}
		res := together(fns...)
		if res[0].err != nil || res[0].result != rOK {
			t.Fatalf("round %d set: %v %v", round, res[0].result, res[0].err)
		}
		for i, r := range res[1:] {
			if r.err != nil || (r.result != rOK && r.result != rInvalid) {
				t.Fatalf("round %d recovery %d: %v %v", round, i, r.result, r.err)
			}
		}
		expect(t, "old code afterwards", h.recover(old.lookupID).Result, rInvalid)
		expect(t, "new code afterwards", h.recover(next.lookupID).Result, rOK)
		if m, w := h.recoveryRows(a); m != 1 || w != 1 {
			t.Fatalf("round %d: %d methods, %d wrappers", round, m, w)
		}
	}
	h.noInternalErrors()
}

// Concurrent sets on one account serialize on the account lock: all succeed, exactly one code
// (the last to commit) survives, and the account holds one recovery method and wrapper.
func TestRecoveryCodeConcurrentSets(t *testing.T) {
	h := newHarness(t)
	a, _ := h.newAccountWith(kApple, "concurrent-set")
	const n = 4
	codes := make([]*recoveryCode, n)
	var fns []func() raceResult
	for i := range n {
		codes[i] = newRecoveryCode(t)
		sc := h.proof(a, setRecoveryAuth(a.recoveryOp(t, codes[i])))
		fns = append(fns, func() raceResult { return h.trySet(sc) })
	}
	for i, r := range together(fns...) {
		if r.err != nil || r.result != rOK {
			t.Fatalf("set %d: %v %v", i, r.result, r.err)
		}
	}
	working := 0
	for _, rc := range codes {
		if h.recover(rc.lookupID).Result == rOK {
			working++
		}
	}
	if m, w := h.recoveryRows(a); working != 1 || m != 1 || w != 1 {
		t.Fatalf("%d codes work; %d methods, %d wrappers", working, m, w)
	}
	h.noInternalErrors()
}

// Removing the code races its replacement: both serialize on the account lock, and the account
// ends with at most one recovery code whose method and wrapper agree.
func TestRecoveryCodeRemoveRace(t *testing.T) {
	h := newHarness(t)
	a, _ := h.newAccountWith(kApple, "remove-race")
	for round := range 10 {
		first := h.setRecovery(a, newRecoveryCode(t))
		expect(t, "set", first.Result, rOK)
		next := newRecoveryCode(t)
		set := h.proof(a, setRecoveryAuth(a.recoveryOp(t, next)))
		rm := h.proof(a, &loginv2.AccountAuthorization{Operation: &loginv2.AccountAuthorization_RemoveMethod{
			RemoveMethod: &loginv2.RemoveMethodOperation{MethodId: first.Method.MethodId}}})
		res := together(
			func() raceResult { return h.trySet(set) },
			func() raceResult {
				var r loginv2.RemoveMethodResponse
				err := h.c.Call(context.Background(), svcName+"RemoveMethod", &loginv2.RemoveMethodRequest{Authorization: rm}, &r)
				return raceResult{r.Result, err}
			},
		)
		if res[0].err != nil || res[0].result != rOK || res[1].err != nil || (res[1].result != rOK && res[1].result != rNotFound) {
			t.Fatalf("round %d: %v", round, res)
		}
		m, w := h.recoveryRows(a)
		if m != w || m != 1 {
			t.Fatalf("round %d: %d methods, %d wrappers", round, m, w)
		}
		h.advance(time.Minute)
	}
	h.noInternalErrors()
}
