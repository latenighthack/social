package login

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"math/big"
	"sync"
	"testing"
	"time"

	commonv1 "github.com/latenighthack/social/go/gen/common/v1"
	loginv2 "github.com/latenighthack/social/go/gen/login/v2"
	"github.com/latenighthack/social/go/internal/signing"
	"github.com/latenighthack/social/go/socialtest"
	"google.golang.org/protobuf/proto"
)

func TestTicketRules(t *testing.T) {
	h := newHarness(t)

	// Expired ticket.
	r := h.social(kApple, "t-1")
	h.advance(ticketTTL)
	expect(t, "expired ticket", h.createWithPlatform(newAcct(t), r.BindTicket).Result, rExpired)

	// A retry by the same account replays the recorded outcome; another account gets INVALID.
	r = h.social(kApple, "t-2")
	a := newAcct(t)
	first := h.createWithPlatform(a, r.BindTicket)
	expect(t, "create", first.Result, rOK)
	retry := h.createWithPlatform(a, r.BindTicket)
	expect(t, "same-account retry", retry.Result, rOK)
	if !proto.Equal(retry.Method, first.Method) {
		t.Fatal("retry did not return the recorded method")
	}
	expect(t, "reused by another account", h.createWithPlatform(newAcct(t), r.BindTicket).Result, rInvalid)
	expect(t, "reused for bind by another account", h.bind(newAcct(t), r.BindTicket, 0).Result, rInvalid)

	// Ticket must hash to bind_ticket_hash; a made-up ticket is unknown.
	r = h.social(kApple, "t-3")
	b := newAcct(t)
	auth := &loginv2.AccountAuthorization{BindTicketHash: sha([]byte("other")),
		Operation: &loginv2.AccountAuthorization_CreateAccount{CreateAccount: &loginv2.CreateAccountOperation{Keyring: b.keyring(t)}}}
	expect(t, "hash mismatch", h.createRaw(r.BindTicket, h.signed(b, auth)).Result, rInvalid)
	expect(t, "unknown ticket", h.createWithPlatform(b, randomBytes(32)).Result, rInvalid)

	// Validation failures leave the ticket redeemable.
	bad := b.keyring(t)
	bad.Revision = 2
	auth = &loginv2.AccountAuthorization{BindTicketHash: sha(r.BindTicket),
		Operation: &loginv2.AccountAuthorization_CreateAccount{CreateAccount: &loginv2.CreateAccountOperation{Keyring: bad}}}
	expect(t, "bad keyring", h.createRaw(r.BindTicket, h.signed(b, auth)).Result, rInvalid)
	w := b.platformWrapper(t)
	w.Ciphertext = w.Ciphertext[:59]
	expect(t, "bad wrapper", h.create(b, r.BindTicket, w).Result, rInvalid)
	prf := b.platformWrapper(t)
	prf.Kind, prf.KekHint = uPRF, nil
	expect(t, "PRF wrapper for a social method", h.create(b, r.BindTicket, prf).Result, rInvalid)
	expect(t, "existing account", h.createWithPlatform(a, r.BindTicket).Result, rAcctExists)
	expect(t, "ticket still good", h.createWithPlatform(b, r.BindTicket).Result, rOK)

	// Bind: an expired ticket, an unknown account, a stale revision.
	r = h.social(kGoogle, "t-4")
	expect(t, "bind unknown account", h.bind(newAcct(t), r.BindTicket, 0).Result, rUnknownAcct)
	expect(t, "bind stale revision", h.bind(a, r.BindTicket, 7, a.platformWrapper(t)).Result, rConflict)
	expect(t, "bind after fixes", h.bind(a, r.BindTicket, 0).Result, rOK)
	r = h.social(kGoogle, "t-5")
	h.advance(ticketTTL + time.Second)
	expect(t, "bind expired", h.bind(a, r.BindTicket, 0).Result, rExpired)
}

// Two tickets for one subject exist before either is redeemed; the unique constraint lets the
// first binding win and the other account gets ALREADY_BOUND, and nothing is merged.
func TestSubjectCollision(t *testing.T) {
	h := newHarness(t)
	t1, t2 := h.social(kApple, "dup").BindTicket, h.social(kApple, "dup").BindTicket
	a, b := newAcct(t), newAcct(t)
	expect(t, "A creates", h.createWithPlatform(a, t1).Result, rOK)
	expect(t, "B creates with the same subject", h.createWithPlatform(b, t2).Result, rBound)
	expect(t, "B's account was rolled back", rOKIf(h.count("login_accounts") == 1), rOK)
	expect(t, "recorded ALREADY_BOUND", h.createWithPlatform(b, t2).Result, rBound)

	// B exists via Google and tries to bind A's Apple subject.
	b2, _ := h.newAccountWith(kGoogle, "b-google")
	t3 := h.social(kApple, "dup") // bound: this is A's login, no ticket
	expect(t, "bound login", t3.Result, rOK)
	if !bytes.Equal(t3.Keyring.AccountId, a.id) {
		t.Fatal("bound login returned the wrong account")
	}
	t4 := h.social(kApple, "dup-2").BindTicket
	t5 := h.social(kApple, "dup-2").BindTicket
	expect(t, "A binds dup-2", h.bind(a, t4, 0).Result, rOK)
	expect(t, "B binds dup-2", h.bind(b2, t5, 0).Result, rBound)
	expect(t, "A again with the second ticket is idempotent", h.bind(a, h.social(kApple, "dup-3").BindTicket, 0).Result, rOK)
}

func rOKIf(ok bool) loginv2.LoginResult {
	if ok {
		return rOK
	}
	return rInvalid
}

func TestConcurrentBindsOfOneSubject(t *testing.T) {
	h := newHarness(t)
	const n = 8
	tickets := make([][]byte, n)
	for i := range tickets {
		tickets[i] = h.social(kGoogle, "contested").BindTicket
	}
	results := make([]loginv2.LoginResult, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = h.createWithPlatform(newAcct(t), tickets[i]).Result
		}()
	}
	wg.Wait()
	if ok, bound := countResults(results, rOK), countResults(results, rBound); ok != 1 || bound != n-1 {
		t.Fatalf("concurrent CreateAccount on one subject: %v", results)
	}
	if h.count("login_accounts") != 1 || h.count("login_methods") != 1 {
		t.Fatal("losers left rows behind")
	}

	// Concurrent Bind of one subject into different existing accounts.
	accts := make([]*acct, n)
	for i := range accts {
		accts[i], _ = h.newAccountWith(kApple, "owner-"+string(rune('a'+i)))
		tickets[i] = h.social(kGoogle, "contested-2").BindTicket
	}
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = h.bind(accts[i], tickets[i], 0).Result
		}()
	}
	wg.Wait()
	if ok := countResults(results, rOK); ok != 1 || countResults(results, rBound) != n-1 {
		t.Fatalf("concurrent Bind on one subject: %v", results)
	}
}

func TestConcurrentCreateAccount(t *testing.T) {
	h := newHarness(t)
	const n = 8
	a := newAcct(t)
	tickets := make([][]byte, n)
	for i := range tickets {
		tickets[i] = h.social(kGoogle, "subject-"+string(rune('a'+i))).BindTicket
	}
	results := make([]loginv2.LoginResult, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() { defer wg.Done(); results[i] = h.createWithPlatform(a, tickets[i]).Result }()
	}
	wg.Wait()
	if countResults(results, rOK) != 1 || countResults(results, rAcctExists) != n-1 {
		t.Fatalf("one account id, many tickets: %v", results)
	}
	// One ticket raced by many accounts: the ticket lock lets exactly one consume it.
	ticket := h.social(kGoogle, "one-ticket").BindTicket
	for i := range n {
		wg.Add(1)
		go func() { defer wg.Done(); results[i] = h.createWithPlatform(newAcct(t), ticket).Result }()
	}
	wg.Wait()
	if countResults(results, rOK) != 1 || countResults(results, rInvalid) != n-1 {
		t.Fatalf("one ticket, many accounts: %v", results)
	}
	if h.count("login_accounts") != 2 {
		t.Fatalf("accounts %d", h.count("login_accounts"))
	}
}

func countResults(rs []loginv2.LoginResult, want loginv2.LoginResult) int {
	n := 0
	for _, r := range rs {
		if r == want {
			n++
		}
	}
	return n
}

func TestAuthorizationVerification(t *testing.T) {
	h := newHarness(t)
	a, _ := h.newAccountWith(kApple, "auth-owner")
	listOp := func() *loginv2.AccountAuthorization {
		return &loginv2.AccountAuthorization{Operation: &loginv2.AccountAuthorization_ListMethods{ListMethods: &loginv2.ListMethodsOperation{}}}
	}
	call := func(sc *commonv1.SignedContent) loginv2.LoginResult {
		var r loginv2.ListMethodsResponse
		h.call("ListMethods", &loginv2.ListMethodsRequest{Authorization: sc}, &r)
		return r.Result
	}
	expect(t, "valid", call(h.proof(a, listOp())), rOK)
	expect(t, "missing", call(nil), rInvalid)

	wrongAud := listOp()
	wrongAud.Audience = "login.v2:other.example"
	expect(t, "wrong audience", call(h.proof(a, wrongAud)), rInvalid)

	mismatch := &loginv2.AccountAuthorization{Operation: &loginv2.AccountAuthorization_GetWrappedKeyring{GetWrappedKeyring: &loginv2.GetWrappedKeyringOperation{}}}
	expect(t, "operation mismatch", call(h.proof(a, mismatch)), rInvalid)

	withTicket := listOp()
	withTicket.BindTicketHash = sha([]byte("x"))
	expect(t, "ticket hash on a nonce RPC", call(h.proof(a, withTicket)), rInvalid)

	expect(t, "no challenge", call(h.signed(a, listOp())), rInvalid)

	tampered := h.proof(a, listOp())
	tampered.Content = append(tampered.Content, 0x1a, 0x00) // unknown field appended after signing
	expect(t, "tampered content", call(tampered), rUnauthorized())

	flipped := h.proof(a, listOp())
	flipped.Signatures[0].Signature[10] ^= 1
	expect(t, "bad signature", call(flipped), rUnauth)

	other := newAcct(t)
	impostor := listOp()
	impostor.AccountId = a.id
	content, _ := proto.Marshal(withChallenge(h, impostor))
	sc, _ := signing.Sign(other.key, signing.LabelAccountAuthorization, content)
	sc.Signatures[0].SignerKeyHash = signing.KeyHash(&a.key.PublicKey)
	expect(t, "signed by another key", call(sc), rUnauth)

	wrongLabel := listOp()
	wrongLabel.AccountId = a.id
	content, _ = proto.Marshal(withChallenge(h, wrongLabel))
	sc, _ = signing.Sign(a.key, signing.LabelDirectInvite, content)
	expect(t, "wrong label", call(sc), rUnauth)

	two := h.proof(a, listOp())
	two.Signatures = append(two.Signatures, two.Signatures[0])
	expect(t, "two signatures", call(two), rInvalid)

	short := h.proof(a, listOp())
	short.Signatures[0].Signature = short.Signatures[0].Signature[:63]
	expect(t, "short signature", call(short), rInvalid)

	badKey := listOp()
	content, _ = proto.Marshal(&loginv2.AccountAuthorization{Audience: testAudience, AccountId: make([]byte, 33), Challenge: h.nonce(pAccountProof), Operation: badKey.Operation})
	sc, _ = signing.Sign(a.key, signing.LabelAccountAuthorization, content)
	expect(t, "invalid account point", call(sc), rInvalid)

	// High-S signatures verify (ktcrypto does not normalize).
	hs := h.proof(a, listOp())
	n := elliptic.P256().Params().N
	s := new(big.Int).SetBytes(hs.Signatures[0].Signature[32:])
	new(big.Int).Sub(n, s).FillBytes(hs.Signatures[0].Signature[32:])
	expect(t, "high-S", call(hs), rOK)

	expect(t, "unknown account", call(h.proof(newAcct(t), listOp())), rUnknownAcct)

	// A replayed authorization (same nonce) is refused; the nonce is single-use.
	sc = h.proof(a, listOp())
	expect(t, "first use", call(sc), rOK)
	expect(t, "replayed authorization", call(sc), rInvalid)
	// An OIDC nonce cannot authorize management; an expired nonce is EXPIRED.
	oidcNonce := listOp()
	oidcNonce.Challenge = h.nonce(pOIDC)
	expect(t, "wrong-purpose nonce", call(h.signed(a, oidcNonce)), rInvalid)
	late := h.proof(a, listOp())
	h.advance(nonceTTL)
	expect(t, "expired nonce", call(late), rExpired)
	_ = ecdsa.PublicKey{}
}

func rUnauthorized() loginv2.LoginResult { return rUnauth }

func withChallenge(h *harness, a *loginv2.AccountAuthorization) *loginv2.AccountAuthorization {
	a.Audience, a.Challenge = testAudience, h.nonce(pAccountProof)
	return a
}

func TestRemoveMethodRules(t *testing.T) {
	h := newHarness(t)
	a, apple := h.newAccountWith(kApple, "rm-apple")
	expect(t, "last method", h.remove(a, apple.MethodId), rLastMethod)
	expect(t, "unknown method", h.remove(a, randomBytes(16)), rNotFound)
	b, bm := h.newAccountWith(kGoogle, "rm-other")
	expect(t, "another account's method", h.remove(a, bm.MethodId), rNotFound)
	_ = b

	g := h.social(kGoogle, "rm-google")
	gm := h.bind(a, g.BindTicket, 0)
	expect(t, "bind", gm.Result, rOK)
	expect(t, "remove non-last", h.remove(a, gm.Method.MethodId), rOK)
	expect(t, "removed login no longer works", h.social(kGoogle, "rm-google").Result, rNeeds)

	// Concurrent removals on a two-method account: one wins, the other gets LAST_METHOD.
	g2 := h.bind(a, h.social(kGoogle, "rm-google-2").BindTicket, 0)
	var wg sync.WaitGroup
	results := make([]loginv2.LoginResult, 2)
	for i, id := range [][]byte{apple.MethodId, g2.Method.MethodId} {
		wg.Add(1)
		go func() { defer wg.Done(); results[i] = h.remove(a, id) }()
	}
	wg.Wait()
	if countResults(results, rOK) != 1 || countResults(results, rLastMethod) != 1 {
		t.Fatalf("concurrent remove: %v", results)
	}
}

// A passkey whose PRF wrapper is the account's only current wrapper cannot be removed; removing
// a passkey deletes its wrapper; afterwards its assertions are INVALID (revocation).
func TestRemoveLastUnlockRouteAndRevocation(t *testing.T) {
	h := newHarness(t)
	reg, cred := h.register("Only Key", socialtest.CreateOptions{PRFEnabled: true})
	a := newAcct(t)
	expect(t, "create", h.create(a, reg.BindTicket, a.prfWrapper(t, reg.Method.MethodId, cred.ID, prfOutput(cred))).Result, rOK)
	g := h.bind(a, h.social(kGoogle, "unlockless").BindTicket, 0)
	expect(t, "bind google", g.Result, rOK)
	expect(t, "remove the only unlock route", h.remove(a, reg.Method.MethodId), rLastUnlock)

	put := h.put(a, &loginv2.PutWrappedKeyringOperation{ExpectedRevision: 1, PutWrappers: []*loginv2.RootWrapper{a.platformWrapper(t)}})
	expect(t, "add platform wrapper", put.Result, rOK)
	expect(t, "remove passkey now", h.remove(a, reg.Method.MethodId), rOK)
	l := h.list(a)
	if l.PasskeyPrfWrappers != 0 || l.PlatformSecretWrappers != 1 || len(l.Methods) != 1 {
		t.Fatalf("after revoke: %v", l)
	}
	expect(t, "revoked credential", h.assert(cred, socialtest.GetOptions{}).Result, rInvalid)
}

func TestKeyringCAS(t *testing.T) {
	h := newHarness(t)
	a, _ := h.newAccountWith(kApple, "cas")

	// A keyring write at the stored revision + 1 succeeds; a writer behind gets REVISION_CONFLICT
	// with the stored revision, re-reads and retries.
	a.revision = 2
	k2 := a.keyring(t)
	r := h.put(a, &loginv2.PutWrappedKeyringOperation{ExpectedRevision: 1, Keyring: k2})
	expect(t, "put rev 2", r.Result, rOK)
	if r.Revision != 2 {
		t.Fatalf("revision %d", r.Revision)
	}
	stale := h.put(a, &loginv2.PutWrappedKeyringOperation{ExpectedRevision: 1, Keyring: k2})
	expect(t, "stale writer", stale.Result, rConflict)
	if stale.Revision != 2 {
		t.Fatalf("conflict revision %d", stale.Revision)
	}
	got := h.get(a)
	expect(t, "get", got.Result, rOK)
	if !proto.Equal(got.Keyring.Keyring, k2) {
		t.Fatal("get returned a stale keyring")
	}
	skip := a.keyring(t)
	skip.Revision = 4
	expect(t, "revision skip", h.put(a, &loginv2.PutWrappedKeyringOperation{ExpectedRevision: 2, Keyring: skip}).Result, rInvalid)
	expect(t, "empty op", h.put(a, &loginv2.PutWrappedKeyringOperation{ExpectedRevision: 2}).Result, rInvalid)

	// Concurrent CAS writers at the same revision: exactly one wins.
	a.revision = 3
	k3 := a.keyring(t)
	var wg sync.WaitGroup
	results := make([]loginv2.LoginResult, 4)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = h.put(a, &loginv2.PutWrappedKeyringOperation{ExpectedRevision: 2, Keyring: k3}).Result
		}()
	}
	wg.Wait()
	if countResults(results, rOK) != 1 || countResults(results, rConflict) != 3 {
		t.Fatalf("concurrent CAS: %v", results)
	}

	// Deleting the last current-generation wrapper is refused; a wrapper-only change keeps the revision.
	expect(t, "delete last wrapper", h.put(a, &loginv2.PutWrappedKeyringOperation{ExpectedRevision: 3, DeleteUnlockIds: [][]byte{a.platformUnlock}}).Result, rLastUnlock)
	second := platformWrapperFor(t, a.id, randomBytes(16), randomBytes(32), a.root, a.gen)
	wr := h.put(a, &loginv2.PutWrappedKeyringOperation{ExpectedRevision: 3, PutWrappers: []*loginv2.RootWrapper{second}, DeleteUnlockIds: [][]byte{a.platformUnlock}})
	expect(t, "replace wrapper", wr.Result, rOK)
	if wr.Revision != 3 {
		t.Fatal("wrapper-only change moved the revision")
	}
	changeKind := proto.Clone(second).(*loginv2.RootWrapper)
	changeKind.Kind, changeKind.KekHint = uPRF, nil
	expect(t, "kind change", h.put(a, &loginv2.PutWrappedKeyringOperation{ExpectedRevision: 3, PutWrappers: []*loginv2.RootWrapper{changeKind}}).Result, rInvalid)
	wrongGen := proto.Clone(second).(*loginv2.RootWrapper)
	wrongGen.RootGeneration = 2
	expect(t, "wrapper generation", h.put(a, &loginv2.PutWrappedKeyringOperation{ExpectedRevision: 3, PutWrappers: []*loginv2.RootWrapper{wrongGen}}).Result, rInvalid)

	// Root rotation: new generation, every old wrapper dropped in the same write.
	a.root, a.gen, a.revision = randomBytes(32), 2, 4
	rot := h.put(a, &loginv2.PutWrappedKeyringOperation{ExpectedRevision: 3, Keyring: a.keyring(t), PutWrappers: []*loginv2.RootWrapper{a.platformWrapper(t)}})
	expect(t, "rotation", rot.Result, rOK)
	wk := h.get(a).Keyring
	if len(wk.Wrappers) != 1 || wk.Wrappers[0].RootGeneration != 2 || h.count("login_wrappers") != 1 {
		t.Fatalf("rotation left old wrappers: %d", h.count("login_wrappers"))
	}
	if unlockPlatform(t, wk, a.platformUnlock, a.platformSecret) == nil {
		t.Fatal("rotated keyring does not unlock")
	}
	// A rotation without a new-generation wrapper would leave no route.
	a.root, a.gen, a.revision = randomBytes(32), 3, 5
	expect(t, "rotation without wrappers", h.put(a, &loginv2.PutWrappedKeyringOperation{ExpectedRevision: 4, Keyring: a.keyring(t)}).Result, rLastUnlock)

	// Wrapper cap.
	a.root, a.gen, a.revision = nil, 2, 4
	var many []*loginv2.RootWrapper
	for range maxWrappers {
		many = append(many, platformWrapperFor(t, a.id, randomBytes(16), randomBytes(32), randomBytes(32), 2))
	}
	expect(t, "wrapper cap", h.put(a, &loginv2.PutWrappedKeyringOperation{ExpectedRevision: 4, PutWrappers: many}).Result, rLimit)
}

func TestMethodCap(t *testing.T) {
	h := newHarness(t)
	a, _ := h.newAccountWith(kApple, "cap-0")
	for i := 1; i < maxMethods; i++ {
		expect(t, "bind", h.bind(a, h.social(kGoogle, "cap-"+string(rune('a'+i))).BindTicket, 0).Result, rOK)
	}
	expect(t, "21st method", h.bind(a, h.social(kGoogle, "cap-over").BindTicket, 0).Result, rLimit)
}

func TestRateLimits(t *testing.T) {
	h := newHarness(t, withConfig(func(c *Config) { c.GlobalBudgetPerMinute, c.AccountBudgetPerMinute = 5, 3 }))
	var r loginv2.RequestNonceResponse
	for i := range 6 {
		h.call("RequestNonce", &loginv2.RequestNonceRequest{Purpose: pOIDC}, &r)
		if want := rOKIf(i < 5); r.Result != want && !(i == 5 && r.Result == rRateLimited) {
			t.Fatalf("request %d: %v", i, r.Result)
		}
	}
	expect(t, "sixth", r.Result, rRateLimited)
	expect(t, "phone start shares the budget", h.startPhone("+14155550100", ""), rRateLimited)
	h.advance(time.Minute)
	expect(t, "next window", h.startPhone("+14155550100", ""), rOK)
}

func TestAccountRateLimit(t *testing.T) {
	h := newHarness(t, withConfig(func(c *Config) { c.AccountBudgetPerMinute = 3 }))
	a, _ := h.newAccountWith(kApple, "busy") // CreateAccount spends one
	expect(t, "1", h.list(a).Result, rOK)
	expect(t, "2", h.list(a).Result, rOK)
	sc := h.proof(a, &loginv2.AccountAuthorization{Operation: &loginv2.AccountAuthorization_ListMethods{ListMethods: &loginv2.ListMethodsOperation{}}})
	var r loginv2.ListMethodsResponse
	h.call("ListMethods", &loginv2.ListMethodsRequest{Authorization: sc}, &r)
	expect(t, "over budget", r.Result, rRateLimited)
	expect(t, "other accounts unaffected", h.list(func() *acct { b, _ := h.newAccountWith(kApple, "calm"); return b }()).Result, rOK)
	h.advance(time.Minute)
	h.call("ListMethods", &loginv2.ListMethodsRequest{Authorization: sc}, &r)
	expect(t, "the nonce was not spent while rate limited", r.Result, rOK)
}
