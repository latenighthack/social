package socialtest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// Provider selects the default issuer string a fake issuer stamps into tokens.
type Provider string

const (
	Apple  Provider = "apple"
	Google Provider = "google"
)

// DefaultIssuer is the real provider's `iss` value, which production verifiers check for.
func (p Provider) DefaultIssuer() string {
	if p == Apple {
		return "https://appleid.apple.com"
	}
	return "https://accounts.google.com"
}

// Claims are the id_token claims a test wants. Zero Iss defaults to the provider's real issuer,
// zero Exp to an hour from the issuer's clock, zero Iat to now.
type Claims struct {
	Iss, Aud, Sub, Nonce, Email string
	EmailVerified               bool
	Iat, Exp                    time.Time
	// Extra claims are merged last and may override anything above.
	Extra map[string]any
}

// Issuer is a fake OIDC provider: an RSA key, a JWKS endpoint, and a discovery document.
type Issuer struct {
	Provider Provider
	// Now supplies the clock for default iat/exp; nil means time.Now.
	Now func() time.Time
	// KeyID is the kid in JWKS and token headers.
	KeyID string

	mu     sync.Mutex
	key    *rsa.PrivateKey
	server *httptest.Server
}

// StartIssuer starts the issuer's HTTP server. Call Close when done.
func StartIssuer(p Provider) (*Issuer, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	i := &Issuer{Provider: p, KeyID: "social-test-key-1", key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/jwks", i.serveJWKS)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                p.DefaultIssuer(),
			"jwks_uri":                              i.JWKSURL(),
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	i.server = httptest.NewServer(mux)
	return i, nil
}

// NewIssuer starts an issuer that closes at test end.
func NewIssuer(t testing.TB, p Provider) *Issuer {
	t.Helper()
	i, err := StartIssuer(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(i.Close)
	return i
}

func (i *Issuer) Close() { i.server.Close() }

// URL is the issuer server's base URL.
func (i *Issuer) URL() string { return i.server.URL }

// JWKSURL is the JWKS endpoint to hand to the verifier under test.
func (i *Issuer) JWKSURL() string { return i.server.URL + "/jwks" }

// DiscoveryURL serves a minimal openid-configuration whose jwks_uri points at JWKSURL.
func (i *Issuer) DiscoveryURL() string { return i.server.URL + "/.well-known/openid-configuration" }

// Rotate replaces the signing key (and kid), so tokens minted before it no longer verify.
func (i *Issuer) Rotate(kid string) error {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}
	i.mu.Lock()
	i.key, i.KeyID = key, kid
	i.mu.Unlock()
	return nil
}

func (i *Issuer) serveJWKS(w http.ResponseWriter, _ *http.Request) {
	i.mu.Lock()
	pub, kid := i.key.PublicKey, i.KeyID
	i.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
		"kty": "RSA", "alg": "RS256", "use": "sig", "kid": kid,
		"n": b64(pub.N.Bytes()), "e": b64(big.NewInt(int64(pub.E)).Bytes()),
	}}})
}

func (i *Issuer) now() time.Time {
	if i.Now != nil {
		return i.Now()
	}
	return time.Now()
}

// Mint signs a valid id_token with the issuer's key.
func (i *Issuer) Mint(c Claims) string {
	i.mu.Lock()
	key, kid := i.key, i.KeyID
	i.mu.Unlock()
	return i.mintWith(key, kid, c)
}

// MintWrongKey signs with a key that is not published in the JWKS but carries the published kid.
func (i *Issuer) MintWrongKey(c Claims) string {
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return i.mintWith(other, i.KeyID, c)
}

// MintExpired mints a token that expired an hour before the issuer's clock.
func (i *Issuer) MintExpired(c Claims) string {
	now := i.now()
	c.Iat, c.Exp = now.Add(-2*time.Hour), now.Add(-time.Hour)
	return i.Mint(c)
}

// MintWrongAudience replaces the audience with one the verifier will not accept.
func (i *Issuer) MintWrongAudience(c Claims) string {
	c.Aud = "wrong-audience.example"
	return i.Mint(c)
}

func (i *Issuer) mintWith(key *rsa.PrivateKey, kid string, c Claims) string {
	now := i.now()
	if c.Iss == "" {
		c.Iss = i.Provider.DefaultIssuer()
	}
	if c.Iat.IsZero() {
		c.Iat = now
	}
	if c.Exp.IsZero() {
		c.Exp = now.Add(time.Hour)
	}
	body := map[string]any{"iss": c.Iss, "aud": c.Aud, "sub": c.Sub, "iat": c.Iat.Unix(), "exp": c.Exp.Unix()}
	if c.Nonce != "" {
		body["nonce"] = c.Nonce
	}
	if c.Email != "" {
		body["email"] = c.Email
		body["email_verified"] = c.EmailVerified
	}
	for k, v := range c.Extra {
		body[k] = v
	}
	head, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": kid})
	payload, err := json.Marshal(body)
	if err != nil {
		panic(fmt.Sprintf("socialtest: claims: %v", err))
	}
	signing := b64(head) + "." + b64(payload)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	return signing + "." + b64(sig)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
