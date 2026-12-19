package login

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/hkdf"
	"crypto/sha256"
	"database/sql"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/latenighthack/lockers/go/lockers"
	"github.com/latenighthack/lockers/go/lockerstest"
	commonv1 "github.com/latenighthack/social/go/gen/common/v1"
	loginv2 "github.com/latenighthack/social/go/gen/login/v2"
	"github.com/latenighthack/social/go/internal/login/passkey"
	"github.com/latenighthack/social/go/internal/signing"
	"github.com/latenighthack/social/go/socialtest"
	"google.golang.org/protobuf/proto"
)

const (
	testAudience  = "login.v2:test.example"
	appleClient   = "com.example.app"
	googleClient  = "1234.apps.googleusercontent.com"
	rpID          = "login.example"
	rpOrigin      = "https://login.example"
	androidOrigin = "android:apk-key-hash:47DEQpj8HBSa-_TImW-5JCeuQeRkm5NMpJWZG3hSuFU"
	svcName       = "com.latenighthack.social.login.v2.Login/"
)

// Result aliases keep assertions short.
const (
	rOK           = loginv2.LoginResult_LOGIN_RESULT_OK
	rNeeds        = loginv2.LoginResult_LOGIN_RESULT_NEEDS_BINDING
	rInvalid      = loginv2.LoginResult_LOGIN_RESULT_INVALID
	rExpired      = loginv2.LoginResult_LOGIN_RESULT_EXPIRED
	rExhausted    = loginv2.LoginResult_LOGIN_RESULT_EXHAUSTED
	rBound        = loginv2.LoginResult_LOGIN_RESULT_ALREADY_BOUND
	rUnauth       = loginv2.LoginResult_LOGIN_RESULT_UNAUTHORIZED
	rUnavailable  = loginv2.LoginResult_LOGIN_RESULT_PROVIDER_UNAVAILABLE
	rRateLimited  = loginv2.LoginResult_LOGIN_RESULT_RATE_LIMITED
	rLastMethod   = loginv2.LoginResult_LOGIN_RESULT_LAST_METHOD
	rLastUnlock   = loginv2.LoginResult_LOGIN_RESULT_LAST_UNLOCK_ROUTE
	rUnknownAcct  = loginv2.LoginResult_LOGIN_RESULT_UNKNOWN_ACCOUNT
	rAcctExists   = loginv2.LoginResult_LOGIN_RESULT_ACCOUNT_EXISTS
	rConflict     = loginv2.LoginResult_LOGIN_RESULT_REVISION_CONFLICT
	rNotFound     = loginv2.LoginResult_LOGIN_RESULT_NOT_FOUND
	rLimit        = loginv2.LoginResult_LOGIN_RESULT_LIMIT_EXCEEDED
	kApple        = loginv2.MethodKind_METHOD_KIND_APPLE
	kGoogle       = loginv2.MethodKind_METHOD_KIND_GOOGLE
	kPhone        = loginv2.MethodKind_METHOD_KIND_PHONE
	kPasskey      = loginv2.MethodKind_METHOD_KIND_PASSKEY
	pOIDC         = loginv2.NoncePurpose_NONCE_PURPOSE_OIDC
	pAccountProof = loginv2.NoncePurpose_NONCE_PURPOSE_ACCOUNT_PROOF
	uPlatform     = loginv2.UnlockKind_UNLOCK_KIND_PLATFORM_SECRET
	uPRF          = loginv2.UnlockKind_UNLOCK_KIND_PASSKEY_PRF
)

// syncBuffer collects log output from concurrent handlers.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type harness struct {
	t             *testing.T
	srv           *lockerstest.Server
	c             *socialtest.Client
	ext           *Extension
	apple, google *socialtest.Issuer
	sms           *socialtest.SMSSink
	auth          *socialtest.Authenticator
	logs          *syncBuffer
}

type option func(*Config, *[]lockerstest.Option)

func withConfig(f func(*Config)) option { return func(c *Config, _ *[]lockerstest.Option) { f(c) } }

func withHost(o lockerstest.Option) option {
	return func(_ *Config, h *[]lockerstest.Option) { *h = append(*h, o) }
}

func newHarness(t *testing.T, opts ...option) *harness {
	t.Helper()
	h := &harness{t: t, sms: socialtest.NewSMSSink(), logs: &syncBuffer{}}
	h.apple = socialtest.NewIssuer(t, socialtest.Apple)
	h.google = socialtest.NewIssuer(t, socialtest.Google)
	h.auth = socialtest.NewAuthenticator(rpID, rpOrigin)
	cfg := Config{
		DevelopmentMode:        true, // the fake issuers serve JWKS over http://127.0.0.1
		Audience:               testAudience,
		IdentifierKey:          bytes.Repeat([]byte{7}, 32),
		Apple:                  &OIDCConfig{Audiences: []string{appleClient}, JWKSURL: h.apple.JWKSURL()},
		Google:                 &OIDCConfig{Audiences: []string{googleClient}, JWKSURL: h.google.JWKSURL()},
		Phone:                  &PhoneConfig{Sender: h.sms},
		Passkey:                &passkey.Config{RPID: rpID, RPDisplayName: "Login Example", Origins: []string{rpOrigin, androidOrigin}},
		GlobalBudgetPerMinute:  1 << 30,
		AccountBudgetPerMinute: 1 << 30,
		Logger:                 slog.New(slog.NewTextHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	hostOpts := hostStorage(t)
	for _, o := range opts {
		o(&cfg, &hostOpts)
	}
	ext, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h.ext = ext
	hostOpts = append(hostOpts, lockerstest.WithExtension(ext))
	h.srv = lockerstest.Start(t, hostOpts...)
	h.apple.Now, h.google.Now = h.srv.Clock.Now, h.srv.Clock.Now
	h.c = socialtest.NewClient(h.srv.URL)
	return h
}

func (h *harness) call(method string, req, resp proto.Message) {
	h.t.Helper()
	if err := h.c.Call(context.Background(), svcName+method, req, resp); err != nil {
		h.t.Fatalf("%s: %v", method, err)
	}
}

func (h *harness) advance(d time.Duration) { h.srv.Clock.Advance(d) }

func expect(t *testing.T, what string, got, want loginv2.LoginResult) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %v, want %v", what, got, want)
	}
}

// ---- client-side crypto (docs/go/login-v2.md §2), used to prove login returns usable ciphertext

func i64be(v int64) []byte { return i64(v) }

func derive(t testing.TB, ikm, salt []byte, info []byte) []byte {
	k, err := hkdf.Key(sha256.New, ikm, salt, string(info), 32)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func seal(t testing.TB, key, aad, pt []byte) []byte {
	block, _ := aes.NewCipher(key)
	g, _ := cipher.NewGCM(block)
	nonce := randomBytes(12)
	return append(nonce, g.Seal(nil, nonce, pt, aad)...)
}

func open(key, aad, ct []byte) ([]byte, bool) {
	block, _ := aes.NewCipher(key)
	g, _ := cipher.NewGCM(block)
	if len(ct) < 12 {
		return nil, false
	}
	pt, err := g.Open(nil, ct[:12], ct[12:], aad)
	return pt, err == nil
}

// acct is a client: the account key, the root and a platform secret.
type acct struct {
	key            *ecdsa.PrivateKey
	id             []byte
	root           []byte
	gen            int32
	revision       int64
	platformSecret []byte
	platformUnlock []byte
	privateState   []byte
}

func newAcct(t testing.TB) *acct {
	k, err := signing.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return &acct{key: k, id: signing.EncodePublicKey(&k.PublicKey), root: randomBytes(32), gen: 1, revision: 1,
		platformSecret: randomBytes(32), platformUnlock: randomBytes(16), privateState: randomBytes(32)}
}

func (a *acct) keyring(t testing.TB) *loginv2.KeyringEnvelope {
	pt, _ := proto.Marshal(&loginv2.Keyring{AccountPrivateKey: a.key.D.FillBytes(make([]byte, 32)),
		Secrets: []*loginv2.Keyring_KeyringSecret{{Purpose: "private-state", Generation: 1, Secret: a.privateState}}})
	key := derive(t, a.root, nil, pae([]byte("social/login/v2/keyring-key"), a.id, i64be(int64(a.gen))))
	aad := pae([]byte("social/login/v2/keyring"), a.id, i64be(a.revision), i64be(int64(a.gen)), i64be(1))
	return &loginv2.KeyringEnvelope{Revision: a.revision, RootGeneration: a.gen, FormatVersion: 1, Ciphertext: seal(t, key, aad, pt)}
}

func (a *acct) platformWrapper(t testing.TB) *loginv2.RootWrapper {
	return platformWrapperFor(t, a.id, a.platformUnlock, a.platformSecret, a.root, a.gen)
}

func platformWrapperFor(t testing.TB, account, unlock, secret, root []byte, gen int32) *loginv2.RootWrapper {
	kek := derive(t, secret, nil, pae([]byte("social/login/v2/kek/platform-secret"), account, unlock, i64be(int64(gen))))
	aad := pae([]byte("social/login/v2/root-wrapper"), account, unlock, i64be(int64(uPlatform)), i64be(int64(gen)), i64be(1))
	return &loginv2.RootWrapper{UnlockId: unlock, Kind: uPlatform, RootGeneration: gen, FormatVersion: 1, KekHint: []byte("device-1"), Ciphertext: seal(t, kek, aad, root)}
}

// prfOutput stands in for the authenticator's PRF evaluated on passkey.PRFInput.
func prfOutput(cred *socialtest.SoftCredential) []byte {
	m := sha256.Sum256(append(append([]byte("prf"), cred.ID...), passkey.PRFInput...))
	return m[:]
}

func (a *acct) prfWrapper(t testing.TB, methodID, credID, prf []byte) *loginv2.RootWrapper {
	kek := derive(t, prf, nil, pae([]byte("social/login/v2/kek/passkey-prf"), a.id, credID, methodID, i64be(int64(a.gen))))
	aad := pae([]byte("social/login/v2/root-wrapper"), a.id, methodID, i64be(int64(uPRF)), i64be(int64(a.gen)), i64be(1))
	return &loginv2.RootWrapper{UnlockId: methodID, Kind: uPRF, RootGeneration: a.gen, FormatVersion: 1, Ciphertext: seal(t, kek, aad, a.root)}
}

// unlockPlatform recovers the root from a WrappedKeyring with a platform secret and decrypts the
// keyring, returning the private-state secret (nil when nothing unwraps).
func unlockPlatform(t testing.TB, wk *loginv2.WrappedKeyring, unlock, secret []byte) []byte {
	for _, w := range wk.GetWrappers() {
		if w.GetKind() != uPlatform || !bytes.Equal(w.GetUnlockId(), unlock) {
			continue
		}
		gen := int64(w.GetRootGeneration())
		kek := derive(t, secret, nil, pae([]byte("social/login/v2/kek/platform-secret"), wk.GetAccountId(), unlock, i64be(gen)))
		aad := pae([]byte("social/login/v2/root-wrapper"), wk.GetAccountId(), unlock, i64be(int64(uPlatform)), i64be(gen), i64be(1))
		if root, ok := open(kek, aad, w.GetCiphertext()); ok {
			return decryptKeyring(t, wk, root)
		}
	}
	return nil
}

func unlockPRF(t testing.TB, wk *loginv2.WrappedKeyring, methodID, credID, prf []byte) []byte {
	for _, w := range wk.GetWrappers() {
		if w.GetKind() != uPRF || !bytes.Equal(w.GetUnlockId(), methodID) {
			continue
		}
		gen := int64(w.GetRootGeneration())
		kek := derive(t, prf, nil, pae([]byte("social/login/v2/kek/passkey-prf"), wk.GetAccountId(), credID, methodID, i64be(gen)))
		aad := pae([]byte("social/login/v2/root-wrapper"), wk.GetAccountId(), methodID, i64be(int64(uPRF)), i64be(gen), i64be(1))
		if root, ok := open(kek, aad, w.GetCiphertext()); ok {
			return decryptKeyring(t, wk, root)
		}
	}
	return nil
}

func decryptKeyring(t testing.TB, wk *loginv2.WrappedKeyring, root []byte) []byte {
	k := wk.GetKeyring()
	key := derive(t, root, nil, pae([]byte("social/login/v2/keyring-key"), wk.GetAccountId(), i64be(int64(k.GetRootGeneration()))))
	aad := pae([]byte("social/login/v2/keyring"), wk.GetAccountId(), i64be(k.GetRevision()), i64be(int64(k.GetRootGeneration())), i64be(1))
	pt, ok := open(key, aad, k.GetCiphertext())
	if !ok {
		return nil
	}
	var kr loginv2.Keyring
	if err := proto.Unmarshal(pt, &kr); err != nil || len(kr.Secrets) == 0 {
		t.Fatalf("keyring plaintext: %v", err)
	}
	return kr.Secrets[0].Secret
}

// ---- RPC helpers -------------------------------------------------------------------------------

func (h *harness) nonce(p loginv2.NoncePurpose) string {
	h.t.Helper()
	var r loginv2.RequestNonceResponse
	h.call("RequestNonce", &loginv2.RequestNonceRequest{Purpose: p}, &r)
	expect(h.t, "RequestNonce", r.Result, rOK)
	return r.Nonce
}

func (h *harness) issuer(kind loginv2.MethodKind) (*socialtest.Issuer, string) {
	if kind == kApple {
		return h.apple, appleClient
	}
	return h.google, googleClient
}

// socialToken mints a valid token for sub bound to a fresh OIDC nonce. It returns the token and
// the raw nonce to send.
func (h *harness) socialToken(kind loginv2.MethodKind, sub string, mutate func(*socialtest.Claims)) (string, string) {
	iss, aud := h.issuer(kind)
	n := h.nonce(pOIDC)
	claim := n
	if kind == kApple {
		sum := sha256.Sum256([]byte(n))
		claim = strings.ToLower(hexString(sum[:]))
	}
	c := socialtest.Claims{Aud: aud, Sub: sub, Nonce: claim, Email: "shared@example.com", EmailVerified: true}
	if mutate != nil {
		mutate(&c)
	}
	return iss.Mint(c), n
}

func hexString(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, 2*len(b))
	for _, x := range b {
		out = append(out, digits[x>>4], digits[x&15])
	}
	return string(out)
}

func (h *harness) social(kind loginv2.MethodKind, sub string) *loginv2.AuthenticateResponse {
	h.t.Helper()
	tok, n := h.socialToken(kind, sub, nil)
	return h.authSocial(kind, tok, n)
}

func (h *harness) authSocial(kind loginv2.MethodKind, token, nonce string) *loginv2.AuthenticateResponse {
	h.t.Helper()
	var r loginv2.AuthenticateResponse
	h.call("AuthenticateSocial", &loginv2.AuthenticateSocialRequest{Kind: kind, IdToken: token, Nonce: nonce}, &r)
	return &r
}

func (h *harness) startPhone(number, region string) loginv2.LoginResult {
	h.t.Helper()
	var r loginv2.StartPhoneCodeResponse
	h.call("StartPhoneCode", &loginv2.StartPhoneCodeRequest{PhoneNumber: number, DefaultRegion: region}, &r)
	return r.Result
}

func (h *harness) verifyPhone(number, region, code string) *loginv2.AuthenticateResponse {
	h.t.Helper()
	var r loginv2.AuthenticateResponse
	h.call("VerifyPhoneCode", &loginv2.VerifyPhoneCodeRequest{PhoneNumber: number, DefaultRegion: region, Code: code}, &r)
	return &r
}

// phone runs start + verify with the delivered code (advancing past the cooldown first).
func (h *harness) phone(e164 string) *loginv2.AuthenticateResponse {
	h.t.Helper()
	h.advance(phoneCooldown)
	expect(h.t, "StartPhoneCode", h.startPhone(e164, ""), rOK)
	return h.verifyPhone(e164, "", h.sms.LastCode(e164))
}

func (h *harness) beginRegistration(name string) *loginv2.BeginPasskeyRegistrationResponse {
	h.t.Helper()
	var r loginv2.BeginPasskeyRegistrationResponse
	h.call("BeginPasskeyRegistration", &loginv2.BeginPasskeyRegistrationRequest{DisplayName: name}, &r)
	return &r
}

func (h *harness) finishRegistration(ceremony []byte, js string) *loginv2.AuthenticateResponse {
	h.t.Helper()
	var r loginv2.AuthenticateResponse
	h.call("FinishPasskeyRegistration", &loginv2.FinishPasskeyRegistrationRequest{CeremonyId: ceremony, CredentialJson: js}, &r)
	return &r
}

// register creates a passkey and returns the NEEDS_BINDING response.
func (h *harness) register(name string, o socialtest.CreateOptions) (*loginv2.AuthenticateResponse, *socialtest.SoftCredential) {
	h.t.Helper()
	b := h.beginRegistration(name)
	expect(h.t, "BeginPasskeyRegistration", b.Result, rOK)
	js, cred, err := h.auth.Create(b.OptionsJson, o)
	if err != nil {
		h.t.Fatal(err)
	}
	return h.finishRegistration(b.CeremonyId, js), cred
}

func (h *harness) beginAssertion(ids ...[]byte) *loginv2.BeginPasskeyAssertionResponse {
	h.t.Helper()
	var r loginv2.BeginPasskeyAssertionResponse
	h.call("BeginPasskeyAssertion", &loginv2.BeginPasskeyAssertionRequest{CredentialIds: ids}, &r)
	return &r
}

func (h *harness) finishAssertion(ceremony []byte, js string) *loginv2.AuthenticateResponse {
	h.t.Helper()
	var r loginv2.AuthenticateResponse
	h.call("FinishPasskeyAssertion", &loginv2.FinishPasskeyAssertionRequest{CeremonyId: ceremony, CredentialJson: js}, &r)
	return &r
}

// assert runs a discoverable (no ids) or targeted assertion with cred.
func (h *harness) assert(cred *socialtest.SoftCredential, o socialtest.GetOptions, ids ...[]byte) *loginv2.AuthenticateResponse {
	h.t.Helper()
	b := h.beginAssertion(ids...)
	expect(h.t, "BeginPasskeyAssertion", b.Result, rOK)
	js, err := h.auth.Get(b.OptionsJson, cred, o)
	if err != nil {
		h.t.Fatal(err)
	}
	return h.finishAssertion(b.CeremonyId, js)
}

func (h *harness) signed(a *acct, auth *loginv2.AccountAuthorization) *commonv1.SignedContent {
	h.t.Helper()
	auth.AccountId = a.id
	if auth.Audience == "" {
		auth.Audience = testAudience
	}
	content, err := proto.Marshal(auth)
	if err != nil {
		h.t.Fatal(err)
	}
	sc, err := signing.Sign(a.key, signing.LabelAccountAuthorization, content)
	if err != nil {
		h.t.Fatal(err)
	}
	return sc
}

func (h *harness) create(a *acct, ticket []byte, wrappers ...*loginv2.RootWrapper) *loginv2.CreateAccountResponse {
	h.t.Helper()
	auth := &loginv2.AccountAuthorization{BindTicketHash: sha(ticket),
		Operation: &loginv2.AccountAuthorization_CreateAccount{CreateAccount: &loginv2.CreateAccountOperation{Keyring: a.keyring(h.t), Wrappers: wrappers}}}
	return h.createRaw(ticket, h.signed(a, auth))
}

func (h *harness) createRaw(ticket []byte, sc *commonv1.SignedContent) *loginv2.CreateAccountResponse {
	h.t.Helper()
	var r loginv2.CreateAccountResponse
	h.call("CreateAccount", &loginv2.CreateAccountRequest{BindTicket: ticket, Authorization: sc}, &r)
	return &r
}

// createWithPlatform creates a with its platform wrapper.
func (h *harness) createWithPlatform(a *acct, ticket []byte) *loginv2.CreateAccountResponse {
	h.t.Helper()
	return h.create(a, ticket, a.platformWrapper(h.t))
}

func (h *harness) bind(a *acct, ticket []byte, expected int64, wrappers ...*loginv2.RootWrapper) *loginv2.BindResponse {
	h.t.Helper()
	auth := &loginv2.AccountAuthorization{BindTicketHash: sha(ticket),
		Operation: &loginv2.AccountAuthorization_Bind{Bind: &loginv2.BindOperation{Wrappers: wrappers, ExpectedRevision: expected}}}
	var r loginv2.BindResponse
	h.call("Bind", &loginv2.BindRequest{BindTicket: ticket, Authorization: h.signed(a, auth)}, &r)
	return &r
}

func (h *harness) proof(a *acct, auth *loginv2.AccountAuthorization) *commonv1.SignedContent {
	h.t.Helper()
	auth.Challenge = h.nonce(pAccountProof)
	return h.signed(a, auth)
}

func (h *harness) list(a *acct) *loginv2.ListMethodsResponse {
	h.t.Helper()
	var r loginv2.ListMethodsResponse
	h.call("ListMethods", &loginv2.ListMethodsRequest{Authorization: h.proof(a, &loginv2.AccountAuthorization{
		Operation: &loginv2.AccountAuthorization_ListMethods{ListMethods: &loginv2.ListMethodsOperation{}}})}, &r)
	return &r
}

func (h *harness) remove(a *acct, methodID []byte) loginv2.LoginResult {
	h.t.Helper()
	var r loginv2.RemoveMethodResponse
	h.call("RemoveMethod", &loginv2.RemoveMethodRequest{Authorization: h.proof(a, &loginv2.AccountAuthorization{
		Operation: &loginv2.AccountAuthorization_RemoveMethod{RemoveMethod: &loginv2.RemoveMethodOperation{MethodId: methodID}}})}, &r)
	return r.Result
}

func (h *harness) put(a *acct, op *loginv2.PutWrappedKeyringOperation) *loginv2.PutWrappedKeyringResponse {
	h.t.Helper()
	var r loginv2.PutWrappedKeyringResponse
	h.call("PutWrappedKeyring", &loginv2.PutWrappedKeyringRequest{Authorization: h.proof(a, &loginv2.AccountAuthorization{
		Operation: &loginv2.AccountAuthorization_PutWrappedKeyring{PutWrappedKeyring: op}})}, &r)
	return &r
}

func (h *harness) get(a *acct) *loginv2.GetWrappedKeyringResponse {
	h.t.Helper()
	var r loginv2.GetWrappedKeyringResponse
	h.call("GetWrappedKeyring", &loginv2.GetWrappedKeyringRequest{Authorization: h.proof(a, &loginv2.AccountAuthorization{
		Operation: &loginv2.AccountAuthorization_GetWrappedKeyring{GetWrappedKeyring: &loginv2.GetWrappedKeyringOperation{}}})}, &r)
	return &r
}

// newAccountWith runs a social login for sub and creates a fresh account on it.
func (h *harness) newAccountWith(kind loginv2.MethodKind, sub string) (*acct, *loginv2.MethodInfo) {
	h.t.Helper()
	r := h.social(kind, sub)
	expect(h.t, "AuthenticateSocial", r.Result, rNeeds)
	a := newAcct(h.t)
	c := h.createWithPlatform(a, r.BindTicket)
	expect(h.t, "CreateAccount", c.Result, rOK)
	return a, c.Method
}

// count returns the rows in an extension table.
func (h *harness) count(table string) int {
	h.t.Helper()
	var n int
	if err := h.queryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

var _ = lockers.DialectSQLite

// queryRow runs a test query with ? placeholders on either dialect.
func (h *harness) queryRow(query string, args ...any) *sql.Row {
	return h.ext.svc.deps.DB.Raw().QueryRow(h.ext.svc.q(query), args...)
}
