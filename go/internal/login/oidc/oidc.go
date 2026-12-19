// Package oidc verifies Apple and Google OIDC id tokens for login.v2 (docs/go/login-v2.md §5.3).
//
// Tokens must be RS256, signed by a key from the provider's JWKS, carry an exact issuer, an
// audience from the configured client-id list, an `exp` after now and an `iat` no more than 60 s
// ahead of now and no more than 10 minutes old. Signing keys are cached by `kid`. The JWKS is
// fetched lazily: on first use and again only when a token names an unknown `kid`, at most once per
// RefetchInterval. There is no timer-driven refresh.
//
// Errors never carry token contents.
package oidc

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// Issuers of the real providers.
const (
	AppleIssuer       = "https://appleid.apple.com"
	GoogleIssuer      = "https://accounts.google.com"
	GoogleIssuerShort = "accounts.google.com"

	AppleJWKSURL  = "https://appleid.apple.com/auth/keys"
	GoogleJWKSURL = "https://www.googleapis.com/oauth2/v3/certs"
)

var (
	// ErrUnauthorized means the token failed verification.
	ErrUnauthorized = errors.New("oidc: token rejected")
	// ErrUnavailable means the JWKS could not be fetched and no cached key matches.
	ErrUnavailable = errors.New("oidc: provider keys unavailable")
)

const (
	maxJWKSBytes     = 256 << 10
	maxFutureIat     = 60 * time.Second
	maxTokenAge      = 10 * time.Minute
	defaultRefetch   = time.Minute
	minRSAModulusLen = 2048
)

// Config configures one provider's verifier.
type Config struct {
	// Issuers is the exact set of accepted `iss` values.
	Issuers []string
	// Audiences is the accepted client-id list. At least one is required.
	Audiences []string
	// JWKSURL is the provider's key set endpoint.
	JWKSURL string
	// HTTPClient fetches the JWKS. Nil means a client with a 5 s timeout.
	HTTPClient *http.Client
	// Now is the verification clock. Nil means time.Now.
	Now func() time.Time
	// RefetchInterval bounds JWKS fetches triggered by unknown kids. Zero means one minute.
	RefetchInterval time.Duration
}

// Claims are the verified fields login.v2 reads.
type Claims struct {
	Subject string
	// Nonce is the `nonce` claim verbatim (empty when absent).
	Nonce string
	// Profile prefills. Never stored or used for lookup.
	Email, Name, Picture string
}

// Verifier verifies id tokens for one provider.
type Verifier struct {
	cfg  Config
	http *http.Client

	mu        sync.Mutex
	keys      map[string]*rsa.PublicKey
	fetchedAt time.Time // last fetch attempt (success or failure)
	fetched   bool
	lastErr   error
	fetchMu   sync.Mutex
}

// New validates cfg.
func New(cfg Config) (*Verifier, error) {
	if len(cfg.Issuers) == 0 {
		return nil, errors.New("oidc: at least one issuer is required")
	}
	if len(cfg.Audiences) == 0 {
		return nil, errors.New("oidc: at least one audience is required")
	}
	for _, a := range cfg.Audiences {
		if strings.TrimSpace(a) == "" {
			return nil, errors.New("oidc: empty audience")
		}
	}
	if cfg.JWKSURL == "" {
		return nil, errors.New("oidc: JWKS URL is required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.RefetchInterval <= 0 {
		cfg.RefetchInterval = defaultRefetch
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Second}
	}
	return &Verifier{cfg: cfg, http: hc, keys: map[string]*rsa.PublicKey{}}, nil
}

// AppleNonce is the nonce claim Apple tokens must carry for a raw server nonce:
// lowercase hex of its SHA-256.
func AppleNonce(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return fmt.Sprintf("%x", sum[:])
}

type header struct {
	Alg  string          `json:"alg"`
	Kid  string          `json:"kid"`
	Crit json.RawMessage `json:"crit"`
}

// Verify checks token and returns its claims. Errors are ErrUnauthorized or ErrUnavailable.
func (v *Verifier) Verify(ctx context.Context, token string) (*Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, ErrUnauthorized
	}
	hb, err1 := base64.RawURLEncoding.DecodeString(parts[0])
	pb, err2 := base64.RawURLEncoding.DecodeString(parts[1])
	sig, err3 := base64.RawURLEncoding.DecodeString(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return nil, ErrUnauthorized
	}
	var h header
	if json.Unmarshal(hb, &h) != nil || h.Alg != "RS256" || h.Kid == "" || len(h.Crit) != 0 {
		return nil, ErrUnauthorized
	}
	key, err := v.key(ctx, h.Kid)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig) != nil {
		return nil, ErrUnauthorized
	}
	return v.claims(pb)
}

func (v *Verifier) claims(payload []byte) (*Claims, error) {
	dec := json.NewDecoder(strings.NewReader(string(payload)))
	dec.UseNumber()
	var m map[string]any
	if dec.Decode(&m) != nil {
		return nil, ErrUnauthorized
	}
	iss, _ := m["iss"].(string)
	if !slices.Contains(v.cfg.Issuers, iss) {
		return nil, ErrUnauthorized
	}
	if !v.audienceOK(m["aud"]) {
		return nil, ErrUnauthorized
	}
	now := v.cfg.Now()
	exp, ok := unixTime(m["exp"])
	if !ok || !exp.After(now) {
		return nil, ErrUnauthorized
	}
	iat, ok := unixTime(m["iat"])
	if !ok || iat.After(now.Add(maxFutureIat)) || iat.Before(now.Add(-maxTokenAge)) {
		return nil, ErrUnauthorized
	}
	sub, _ := m["sub"].(string)
	if sub == "" || len(sub) > 255 {
		return nil, ErrUnauthorized
	}
	c := &Claims{Subject: sub}
	c.Nonce, _ = m["nonce"].(string)
	c.Email, _ = m["email"].(string)
	c.Name, _ = m["name"].(string)
	c.Picture, _ = m["picture"].(string)
	return c, nil
}

func (v *Verifier) audienceOK(aud any) bool {
	switch a := aud.(type) {
	case string:
		return slices.Contains(v.cfg.Audiences, a)
	case []any:
		for _, x := range a {
			if s, ok := x.(string); ok && slices.Contains(v.cfg.Audiences, s) {
				return true
			}
		}
	}
	return false
}

func unixTime(x any) (time.Time, bool) {
	n, ok := x.(json.Number)
	if !ok {
		return time.Time{}, false
	}
	if i, err := n.Int64(); err == nil {
		return time.Unix(i, 0), true
	}
	f, err := n.Float64()
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(int64(f), 0), true
}

// key returns the cached key for kid, fetching the JWKS when kid is unknown and the refetch
// interval has passed since the last attempt.
func (v *Verifier) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	if k := v.cached(kid); k != nil {
		return k, nil
	}
	v.fetchMu.Lock()
	defer v.fetchMu.Unlock()
	v.mu.Lock()
	k := v.keys[kid]
	due := !v.fetched || !v.cfg.Now().Before(v.fetchedAt.Add(v.cfg.RefetchInterval))
	lastErr := v.lastErr
	v.mu.Unlock()
	if k != nil {
		return k, nil
	}
	if !due {
		if lastErr != nil {
			return nil, ErrUnavailable
		}
		return nil, ErrUnauthorized
	}
	keys, err := v.fetch(ctx)
	v.mu.Lock()
	defer v.mu.Unlock()
	v.fetched, v.fetchedAt, v.lastErr = true, v.cfg.Now(), err
	if err != nil {
		return nil, ErrUnavailable
	}
	v.keys = keys
	if k := keys[kid]; k != nil {
		return k, nil
	}
	return nil, ErrUnauthorized
}

func (v *Verifier) cached(kid string) *rsa.PublicKey {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.keys[kid]
}

type jwk struct {
	Kty, Use, Alg, Kid, N, E string
}

func (v *Verifier) fetch(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.cfg.JWKSURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := v.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("oidc: jwks status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxJWKSBytes {
		return nil, errors.New("oidc: jwks too large")
	}
	var set struct{ Keys []jwk }
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, err
	}
	out := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" || k.Kid == "" || (k.Use != "" && k.Use != "sig") || (k.Alg != "" && k.Alg != "RS256") {
			continue
		}
		nb, err1 := base64.RawURLEncoding.DecodeString(k.N)
		eb, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(eb) == 0 || len(eb) > 4 {
			continue
		}
		n := new(big.Int).SetBytes(nb)
		e := int(new(big.Int).SetBytes(eb).Int64())
		if n.BitLen() < minRSAModulusLen || e < 3 || e%2 == 0 {
			continue
		}
		out[k.Kid] = &rsa.PublicKey{N: n, E: e}
	}
	if len(out) == 0 {
		return nil, errors.New("oidc: jwks has no usable keys")
	}
	return out, nil
}
