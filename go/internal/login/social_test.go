package login

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	loginv2 "github.com/latenighthack/social/go/gen/login/v2"
	"github.com/latenighthack/social/go/socialtest"
)

func TestOIDCNonceRules(t *testing.T) {
	h := newHarness(t)

	// Replay: a valid token and nonce work once.
	tok, n := h.socialToken(kGoogle, "g-1", nil)
	expect(t, "first", h.authSocial(kGoogle, tok, n).Result, rNeeds)
	expect(t, "replayed nonce", h.authSocial(kGoogle, tok, n).Result, rUnauth)

	// Expired nonce (5 min) with an otherwise fresh token.
	tok, n = h.socialToken(kGoogle, "g-2", nil)
	h.advance(nonceTTL)
	fresh := h.google.Mint(socialtest.Claims{Aud: googleClient, Sub: "g-2", Nonce: n})
	expect(t, "expired nonce", h.authSocial(kGoogle, fresh, n).Result, rExpired)
	_ = tok

	// Wrong purpose: an ACCOUNT_PROOF nonce cannot back an OIDC login.
	ap := h.nonce(pAccountProof)
	expect(t, "wrong purpose", h.authSocial(kGoogle, h.google.Mint(socialtest.Claims{Aud: googleClient, Sub: "g-3", Nonce: ap}), ap).Result, rUnauth)

	// Unknown nonce, well formed.
	unknown := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	expect(t, "unknown nonce", h.authSocial(kGoogle, h.google.Mint(socialtest.Claims{Aud: googleClient, Sub: "g-4", Nonce: unknown}), unknown).Result, rUnauth)

	// No nonce at all: v2 has no legacy path (Kotlin SecureDefaults: nonce-less is refused).
	expect(t, "missing nonce", h.authSocial(kGoogle, h.google.Mint(socialtest.Claims{Aud: googleClient, Sub: "g-5"}), "").Result, rInvalid)

	// Token nonce claim does not match the request nonce; the request nonce is not spent.
	n = h.nonce(pOIDC)
	expect(t, "claim mismatch", h.authSocial(kGoogle, h.google.Mint(socialtest.Claims{Aud: googleClient, Sub: "g-6", Nonce: "other"}), n).Result, rUnauth)
	expect(t, "nonce survives mismatch", h.authSocial(kGoogle, h.google.Mint(socialtest.Claims{Aud: googleClient, Sub: "g-6", Nonce: n}), n).Result, rNeeds)

	// Apple: the claim must be the SHA-256 hex of the raw nonce; the raw value is refused.
	n = h.nonce(pOIDC)
	expect(t, "apple raw nonce", h.authSocial(kApple, h.apple.Mint(socialtest.Claims{Aud: appleClient, Sub: "a-1", Nonce: n}), n).Result, rUnauth)
	sum := sha256.Sum256([]byte(n))
	expect(t, "apple hashed nonce", h.authSocial(kApple, h.apple.Mint(socialtest.Claims{Aud: appleClient, Sub: "a-1", Nonce: hexString(sum[:])}), n).Result, rNeeds)
	// Google with the hashed form is refused.
	n = h.nonce(pOIDC)
	sum = sha256.Sum256([]byte(n))
	expect(t, "google hashed nonce", h.authSocial(kGoogle, h.google.Mint(socialtest.Claims{Aud: googleClient, Sub: "g-7", Nonce: hexString(sum[:])}), n).Result, rUnauth)
}

func TestRequestNonce(t *testing.T) {
	h := newHarness(t)
	var r loginv2.RequestNonceResponse
	h.call("RequestNonce", &loginv2.RequestNonceRequest{}, &r)
	expect(t, "unspecified purpose", r.Result, rInvalid)
	h.call("RequestNonce", &loginv2.RequestNonceRequest{Purpose: pOIDC}, &r)
	if raw, err := base64.RawURLEncoding.DecodeString(r.Nonce); err != nil || len(raw) != 32 || r.ExpiresInSeconds != 300 {
		t.Fatalf("nonce shape %q %d", r.Nonce, r.ExpiresInSeconds)
	}
}

func TestTokenVerification(t *testing.T) {
	h := newHarness(t)
	now := h.srv.Clock.Now()
	cases := map[string]struct {
		kind loginv2.MethodKind
		mint func(n string) string
		want loginv2.LoginResult
	}{
		"wrong audience": {kGoogle, func(n string) string {
			return h.google.MintWrongAudience(socialtest.Claims{Aud: googleClient, Sub: "s", Nonce: n})
		}, rUnauth},
		"wrong issuer": {kGoogle, func(n string) string {
			return h.google.Mint(socialtest.Claims{Iss: "https://evil.example", Aud: googleClient, Sub: "s", Nonce: n})
		}, rUnauth},
		"apple issuer on google": {kGoogle, func(n string) string {
			return h.google.Mint(socialtest.Claims{Iss: "https://appleid.apple.com", Aud: googleClient, Sub: "s", Nonce: n})
		}, rUnauth},
		"short google issuer ok": {kGoogle, func(n string) string {
			return h.google.Mint(socialtest.Claims{Iss: "accounts.google.com", Aud: googleClient, Sub: "short-iss", Nonce: n})
		}, rNeeds},
		"wrong key": {kGoogle, func(n string) string {
			return h.google.MintWrongKey(socialtest.Claims{Aud: googleClient, Sub: "s", Nonce: n})
		}, rUnauth},
		"expired": {kGoogle, func(n string) string {
			return h.google.MintExpired(socialtest.Claims{Aud: googleClient, Sub: "s", Nonce: n})
		}, rUnauth},
		"iat future": {kGoogle, func(n string) string {
			return h.google.Mint(socialtest.Claims{Aud: googleClient, Sub: "s", Nonce: n, Iat: now.Add(2 * time.Minute)})
		}, rUnauth},
		"iat too old": {kGoogle, func(n string) string {
			return h.google.Mint(socialtest.Claims{Aud: googleClient, Sub: "s", Nonce: n, Iat: now.Add(-11 * time.Minute)})
		}, rUnauth},
		"iat slightly ahead ok": {kGoogle, func(n string) string {
			return h.google.Mint(socialtest.Claims{Aud: googleClient, Sub: "skew", Nonce: n, Iat: now.Add(50 * time.Second)})
		}, rNeeds},
		"empty sub": {kGoogle, func(n string) string { return h.google.Mint(socialtest.Claims{Aud: googleClient, Sub: "", Nonce: n}) }, rUnauth},
		"long sub": {kGoogle, func(n string) string {
			return h.google.Mint(socialtest.Claims{Aud: googleClient, Sub: strings.Repeat("x", 256), Nonce: n})
		}, rUnauth},
		"audience list": {kGoogle, func(n string) string {
			return h.google.Mint(socialtest.Claims{Sub: "aud-list", Nonce: n, Extra: map[string]any{"aud": []string{"other", googleClient}}})
		}, rNeeds},
		"tampered payload": {kGoogle, func(n string) string {
			tok := h.google.Mint(socialtest.Claims{Aud: googleClient, Sub: "victim", Nonce: n})
			parts := strings.Split(tok, ".")
			body, _ := json.Marshal(map[string]any{"iss": "https://accounts.google.com", "aud": googleClient, "sub": "attacker", "nonce": n, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()})
			return parts[0] + "." + base64.RawURLEncoding.EncodeToString(body) + "." + parts[2]
		}, rUnauth},
		"alg none": {kGoogle, func(n string) string {
			head, _ := json.Marshal(map[string]string{"alg": "none", "kid": h.google.KeyID})
			body, _ := json.Marshal(map[string]any{"iss": "https://accounts.google.com", "aud": googleClient, "sub": "s", "nonce": n, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()})
			return base64.RawURLEncoding.EncodeToString(head) + "." + base64.RawURLEncoding.EncodeToString(body) + "."
		}, rUnauth},
		"garbage": {kGoogle, func(string) string { return "not-a-jwt" }, rUnauth},
		"google token at apple": {kApple, func(n string) string {
			return h.google.Mint(socialtest.Claims{Aud: appleClient, Sub: "s", Nonce: AppleNonceFor(n)})
		}, rUnauth},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			n := h.nonce(pOIDC)
			expect(t, name, h.authSocial(c.kind, c.mint(n), n).Result, c.want)
		})
	}
	tooBig := strings.Repeat("a", maxIDToken+1)
	expect(t, "oversized token", h.authSocial(kGoogle, tooBig, h.nonce(pOIDC)).Result, rInvalid)
	expect(t, "oversized nonce", h.authSocial(kGoogle, "x.y.z", strings.Repeat("n", 129)).Result, rInvalid)
	expect(t, "unknown kind", h.authSocial(kPhone, "x.y.z", "n").Result, rUnavailable)
}

func AppleNonceFor(n string) string {
	sum := sha256.Sum256([]byte(n))
	return hexString(sum[:])
}

// The JWKS is refetched only for an unknown kid, at most once a minute, and never on a timer.
func TestJWKSRotationAndAvailability(t *testing.T) {
	h := newHarness(t)
	expect(t, "warm", h.social(kGoogle, "k-1").Result, rNeeds)
	if err := h.google.Rotate("kid-2"); err != nil {
		t.Fatal(err)
	}
	// Within the refetch interval of the first fetch, an unknown kid is refused...
	expect(t, "unknown kid, gated", h.social(kGoogle, "k-2").Result, rUnauth)
	// ...and accepted after it, via one refetch.
	h.advance(time.Minute)
	expect(t, "unknown kid, refetched", h.social(kGoogle, "k-2").Result, rNeeds)

	// Unreachable JWKS with nothing cached: PROVIDER_UNAVAILABLE.
	h.apple.Close()
	expect(t, "jwks down", h.social(kApple, "a-1").Result, rUnavailable)
}

// Email is never a lookup key: Apple and Google identities sharing a verified email stay unrelated.
func TestEmailMatchDoesNotMerge(t *testing.T) {
	h := newHarness(t)
	a, _ := h.newAccountWith(kApple, "apple-sub")
	r := h.social(kGoogle, "google-sub") // same email "shared@example.com"
	expect(t, "google with same email", r.Result, rNeeds)
	if r.Keyring != nil {
		t.Fatal("email match leaked another account's keyring")
	}
	_ = a
}

func TestProviderUnavailable(t *testing.T) {
	h := newHarness(t, withConfig(func(c *Config) { c.Apple, c.Phone, c.Passkey = nil, nil, nil }))
	expect(t, "apple", h.authSocial(kApple, "x.y.z", "n").Result, rUnavailable)
	expect(t, "phone start", h.startPhone("+14155550100", ""), rUnavailable)
	expect(t, "phone verify", h.verifyPhone("+14155550100", "", "123456").Result, rUnavailable)
	expect(t, "passkey begin", h.beginRegistration("x").Result, rUnavailable)
	expect(t, "passkey assertion", h.beginAssertion().Result, rUnavailable)
	expect(t, "passkey finish", h.finishAssertion([]byte("c"), "{}").Result, rUnavailable)
	expect(t, "passkey finish reg", h.finishRegistration([]byte("c"), "{}").Result, rUnavailable)
	expect(t, "google still works", h.social(kGoogle, "g").Result, rNeeds)
}
