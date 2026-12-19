package login

import (
	"bytes"
	"errors"
	"sync"
	"testing"

	loginv2 "github.com/latenighthack/social/go/gen/login/v2"
	"github.com/latenighthack/social/go/internal/signing"
	"google.golang.org/protobuf/proto"
)

const num = "+14155550199"

func TestPhoneSendCaps(t *testing.T) {
	h := newHarness(t)
	expect(t, "first", h.startPhone(num, ""), rOK)
	expect(t, "cooldown", h.startPhone(num, ""), rRateLimited)
	if h.sms.Count() != 1 {
		t.Fatal("a rate-limited start sent a message")
	}
	for i := 2; i <= phoneSendsPerWin; i++ {
		h.advance(phoneCooldown)
		expect(t, "send", h.startPhone(num, ""), rOK)
	}
	h.advance(phoneCooldown)
	expect(t, "sixth send in 24h", h.startPhone(num, ""), rRateLimited)
	expect(t, "other numbers unaffected", h.startPhone("+14155550198", ""), rOK)
	h.advance(phoneSendWindow)
	expect(t, "next window", h.startPhone(num, ""), rOK)
	expect(t, "invalid number", h.startPhone("12", "US"), rInvalid)
	expect(t, "national form without region", h.startPhone("4155550100", ""), rInvalid)
}

// Kotlin AbuseBudgetRegressionTest: resending does not reset attempts or repeat delivery, and
// exhaustion survives until a new start after the cooldown.
func TestPhoneAttemptsAndCodes(t *testing.T) {
	h := newHarness(t)
	expect(t, "start", h.startPhone(num, ""), rOK)
	code := h.sms.LastCode(num)
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	for i := 1; i < phoneAttempts; i++ {
		expect(t, "wrong guess", h.verifyPhone(num, "", wrong).Result, rInvalid)
	}
	expect(t, "fifth wrong guess", h.verifyPhone(num, "", wrong).Result, rExhausted)
	expect(t, "right code after exhaustion", h.verifyPhone(num, "", code).Result, rExhausted)
	expect(t, "restart within cooldown", h.startPhone(num, ""), rRateLimited)

	h.advance(phoneCooldown)
	expect(t, "restart", h.startPhone(num, ""), rOK)
	code = h.sms.LastCode(num)
	expect(t, "verify", h.verifyPhone(num, "", code).Result, rNeeds)
	expect(t, "code reuse", h.verifyPhone(num, "", code).Result, rInvalid)

	// A new start replaces the code.
	h.advance(phoneCooldown)
	expect(t, "start", h.startPhone(num, ""), rOK)
	old := h.sms.LastCode(num)
	h.advance(phoneCooldown)
	expect(t, "start again", h.startPhone(num, ""), rOK)
	newer := h.sms.LastCode(num)
	if old != newer {
		expect(t, "replaced code", h.verifyPhone(num, "", old).Result, rInvalid)
	}
	expect(t, "current code", h.verifyPhone(num, "", newer).Result, rNeeds)

	// Expiry.
	h.advance(phoneCooldown)
	expect(t, "start", h.startPhone(num, ""), rOK)
	late := h.sms.LastCode(num)
	h.advance(phoneCodeTTL)
	expect(t, "late code", h.verifyPhone(num, "", late).Result, rExpired)
	expect(t, "no challenge now", h.verifyPhone(num, "", late).Result, rInvalid)
	expect(t, "never started", h.verifyPhone("+14155550111", "", "123456").Result, rInvalid)
}

// Kotlin AuthenticationConcurrencyRegressionTest: one OTP cannot authenticate two concurrent
// requests, and concurrent wrong guesses cannot exceed the attempt cap.
func TestPhoneConcurrency(t *testing.T) {
	h := newHarness(t)
	expect(t, "start", h.startPhone(num, ""), rOK)
	code := h.sms.LastCode(num)
	const n = 8
	results := make([]loginv2.LoginResult, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() { defer wg.Done(); results[i] = h.verifyPhone(num, "", code).Result }()
	}
	wg.Wait()
	if countResults(results, rNeeds) != 1 {
		t.Fatalf("one OTP produced %v", results)
	}

	h.advance(phoneCooldown)
	expect(t, "start", h.startPhone(num, ""), rOK)
	code = h.sms.LastCode(num)
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	results = make([]loginv2.LoginResult, 12)
	for i := range results {
		wg.Add(1)
		go func() { defer wg.Done(); results[i] = h.verifyPhone(num, "", wrong).Result }()
	}
	wg.Wait()
	if countResults(results, rInvalid) != phoneAttempts-1 {
		t.Fatalf("concurrent guesses exceeded the cap: %v", results)
	}
	expect(t, "right code after the cap", h.verifyPhone(num, "", code).Result, rExhausted)
}

func TestPhoneSendFailure(t *testing.T) {
	h := newHarness(t)
	h.sms.Err = errors.New("gateway down")
	expect(t, "send fails", h.startPhone(num, ""), rUnavailable)
	code := h.sms.LastCode(num) // recorded by the sink even though "sending" failed
	expect(t, "undelivered code is void", h.verifyPhone(num, "", code).Result, rInvalid)
	h.sms.Err = nil
	h.advance(phoneCooldown)
	expect(t, "recovers", h.startPhone(num, ""), rOK)
}

// StartPhoneCode answers identically for bound and unbound numbers.
func TestPhoneStartDoesNotEnumerate(t *testing.T) {
	h := newHarness(t)
	r := h.phone("+14155550150")
	expect(t, "create", h.createWithPlatform(newAcct(t), r.BindTicket).Result, rOK)
	h.advance(phoneCooldown)
	var bound, unbound loginv2.StartPhoneCodeResponse
	h.call("StartPhoneCode", &loginv2.StartPhoneCodeRequest{PhoneNumber: "+14155550150"}, &bound)
	h.call("StartPhoneCode", &loginv2.StartPhoneCodeRequest{PhoneNumber: "+14155550151"}, &unbound)
	if !proto.Equal(&bound, &unbound) {
		t.Fatalf("bound %v vs unbound %v", &bound, &unbound)
	}
}

// Number reassignment (docs/go/login-v2.md §5.4.1). A valid OTP for a number bound to A returns
// A's ciphertext (as any login) plus a ticket. Redeeming that ticket for another account moves
// the number there atomically; A loses that login route and nothing of A's is given to B.
func TestPhoneReassignment(t *testing.T) {
	h := newHarness(t)
	const number = "+14155550177"
	r := h.phone(number)
	a := newAcct(t)
	expect(t, "A creates on the number", h.createWithPlatform(a, r.BindTicket).Result, rOK)
	aApple := h.bind(a, h.social(kApple, "a-apple").BindTicket, 0)
	expect(t, "A also has Apple", aApple.Result, rOK)

	// The number is recycled. The new holder proves it.
	got := h.phone(number)
	expect(t, "new holder login", got.Result, rOK)
	if !bytes.Equal(got.Keyring.AccountId, a.id) {
		t.Fatal("login on a bound number returns that account's ciphertext")
	}
	// OTP-only takeover (S2): the holder cannot decrypt A's keyring...
	attacker := newAcct(t)
	if unlockPlatform(t, got.Keyring, attacker.platformUnlock, attacker.platformSecret) != nil {
		t.Fatal("OTP alone unlocked the keyring")
	}
	// ...and cannot bind to, remove from, or overwrite A's account: that needs A's key.
	forged := &loginv2.AccountAuthorization{Audience: testAudience, AccountId: a.id, Challenge: h.nonce(pAccountProof),
		Operation: &loginv2.AccountAuthorization_RemoveMethod{RemoveMethod: &loginv2.RemoveMethodOperation{MethodId: aApple.Method.MethodId}}}
	content, _ := proto.Marshal(forged)
	sc, _ := signing.Sign(attacker.key, signing.LabelAccountAuthorization, content)
	var rm loginv2.RemoveMethodResponse
	h.call("RemoveMethod", &loginv2.RemoveMethodRequest{Authorization: sc}, &rm)
	expect(t, "remove with a forged authorization", rm.Result, rUnauth)

	// The new holder creates their own account with the ticket: the number moves.
	b := newAcct(t)
	c := h.createWithPlatform(b, got.BindTicket)
	expect(t, "B takes the number", c.Result, rOK)
	if c.Method.Kind != kPhone || c.Method.Label != "•••• 77" {
		t.Fatalf("moved method: %v", c.Method)
	}
	la := h.list(a)
	if len(la.Methods) != 1 || la.Methods[0].Kind != kApple {
		t.Fatalf("A still lists the number: %v", la.Methods)
	}
	next := h.phone(number)
	expect(t, "number now logs in to B", next.Result, rOK)
	if !bytes.Equal(next.Keyring.AccountId, b.id) || unlockPlatform(t, next.Keyring, b.platformUnlock, b.platformSecret) == nil {
		t.Fatal("number does not lead to B's own keyring")
	}
	for _, w := range next.Keyring.Wrappers {
		if bytes.Equal(w.UnlockId, a.platformUnlock) {
			t.Fatal("A's wrapper reached B")
		}
	}
	expect(t, "A's Apple login is untouched", h.social(kApple, "a-apple").Result, rOK)

	// Moving the number off an account whose only method it is still happens; that account is
	// left with no login method (its enrolled devices keep working without login).
	const lone = "+14155550178"
	c1 := newAcct(t)
	expect(t, "C creates on a lone number", h.createWithPlatform(c1, h.phone(lone).BindTicket).Result, rOK)
	dExisting, _ := h.newAccountWith(kGoogle, "d-google")
	expect(t, "D binds the number", h.bind(dExisting, h.phone(lone).BindTicket, 0).Result, rOK)
	if l := h.list(c1); l.Result != rOK || len(l.Methods) != 0 {
		t.Fatalf("C after losing its only method: %v", l)
	}
	if l := h.list(dExisting); len(l.Methods) != 2 {
		t.Fatalf("D methods: %v", l.Methods)
	}
}

func TestPhoneReassignmentRace(t *testing.T) {
	h := newHarness(t)
	const number = "+14155550188"
	expect(t, "A", h.createWithPlatform(newAcct(t), h.phone(number).BindTicket).Result, rOK)
	tickets := [][]byte{h.phone(number).BindTicket, h.phone(number).BindTicket, h.phone(number).BindTicket}
	results := make([]loginv2.LoginResult, len(tickets))
	var wg sync.WaitGroup
	for i := range tickets {
		wg.Add(1)
		go func() { defer wg.Done(); results[i] = h.createWithPlatform(newAcct(t), tickets[i]).Result }()
	}
	wg.Wait()
	// Each successful redemption moves the number; the database keeps exactly one binding.
	if countResults(results, rOK)+countResults(results, rBound) != len(tickets) || countResults(results, rOK) == 0 {
		t.Fatalf("results %v", results)
	}
	var n int
	if err := h.queryRow(`SELECT COUNT(*) FROM login_methods WHERE kind = ?`, int64(kPhone)).Scan(&n); err != nil || n != 1 {
		t.Fatalf("phone bindings %d %v", n, err)
	}
}
