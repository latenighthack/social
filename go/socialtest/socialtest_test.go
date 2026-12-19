package socialtest

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/latenighthack/lockers/go/lockers"
	loginv1 "github.com/latenighthack/social/go/gen/login/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// verifyRS256 is a tiny reference verifier: fetch the JWKS, check signature, return claims.
func verifyRS256(t *testing.T, jwksURL, token string) (map[string]any, error) {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("not a JWT")
	}
	resp, err := http.Get(jwksURL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var jwks struct{ Keys []struct{ Kid, N, E string } }
	if err := json.NewDecoder(resp.Body).Decode(&jwks); err != nil || len(jwks.Keys) != 1 {
		t.Fatalf("jwks: %v", err)
	}
	dec := func(s string) []byte { b, _ := base64.RawURLEncoding.DecodeString(s); return b }
	pub := &rsa.PublicKey{N: new(big.Int).SetBytes(dec(jwks.Keys[0].N)), E: int(new(big.Int).SetBytes(dec(jwks.Keys[0].E)).Int64())}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], dec(parts[2])); err != nil {
		return nil, err
	}
	var claims map[string]any
	if err := json.Unmarshal(dec(parts[1]), &claims); err != nil {
		t.Fatal(err)
	}
	return claims, nil
}

func TestIssuerMintsVerifiableAndBadTokens(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, p := range []Provider{Apple, Google} {
		iss := NewIssuer(t, p)
		iss.Now = func() time.Time { return now }
		c := Claims{Aud: "app.example", Sub: "user-1", Nonce: "n-1", Email: "a@example.com", EmailVerified: true}

		claims, err := verifyRS256(t, iss.JWKSURL(), iss.Mint(c))
		if err != nil {
			t.Fatalf("%s: good token rejected: %v", p, err)
		}
		if claims["iss"] != p.DefaultIssuer() || claims["aud"] != "app.example" || claims["sub"] != "user-1" ||
			claims["nonce"] != "n-1" || claims["email"] != "a@example.com" || claims["exp"] != float64(now.Add(time.Hour).Unix()) {
			t.Fatalf("%s: claims %v", p, claims)
		}
		if got, _ := verifyRS256(t, iss.JWKSURL(), iss.Mint(Claims{Iss: "https://evil.example", Aud: "a", Sub: "s"})); got["iss"] != "https://evil.example" {
			t.Fatalf("explicit iss ignored: %v", got)
		}
		if _, err := verifyRS256(t, iss.JWKSURL(), iss.MintWrongKey(c)); err == nil {
			t.Fatalf("%s: wrong-key token verified", p)
		}
		expired, err := verifyRS256(t, iss.JWKSURL(), iss.MintExpired(c))
		if err != nil || expired["exp"].(float64) >= float64(now.Unix()) {
			t.Fatalf("%s: expired token should verify cryptographically with past exp: %v %v", p, err, expired)
		}
		wrongAud, err := verifyRS256(t, iss.JWKSURL(), iss.MintWrongAudience(c))
		if err != nil || wrongAud["aud"] == "app.example" {
			t.Fatalf("%s: wrong-aud: %v %v", p, err, wrongAud)
		}
		old := iss.Mint(c)
		if err := iss.Rotate("kid-2"); err != nil {
			t.Fatal(err)
		}
		if _, err := verifyRS256(t, iss.JWKSURL(), old); err == nil {
			t.Fatal("token from before rotation still verifies")
		}
		resp, err := http.Get(iss.DiscoveryURL())
		if err != nil {
			t.Fatal(err)
		}
		var disc map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&disc)
		resp.Body.Close()
		if disc["jwks_uri"] != iss.JWKSURL() {
			t.Fatalf("discovery: %v", disc)
		}
	}
}

func TestSMSSinkRecordsCodesPerNumber(t *testing.T) {
	s := NewSMSSink()
	ctx := context.Background()
	_ = s.Send(ctx, "+14155550100", "Your code is 123456")
	_ = s.Send(ctx, "+14155550101", "Your code is 654321. Do not share.")
	_ = s.Send(ctx, "+14155550100", "Your code is 222333")
	if got := s.Codes("+14155550100"); len(got) != 2 || got[0] != "123456" || got[1] != "222333" {
		t.Fatalf("codes %v", got)
	}
	if s.LastCode("+14155550101") != "654321" || s.LastCode("+10000000000") != "" || s.Count() != 3 {
		t.Fatal("per-number bookkeeping wrong")
	}
	s.Reset()
	if s.Count() != 0 {
		t.Fatal("reset")
	}
}

// loginProbe serves the generated Login service so the client is tested against the real ktbuf server.
type loginProbe struct {
	loginv1.UnimplementedLoginServer
}

func (loginProbe) RequestNonce(context.Context, *loginv1.RequestNonceRequest) (*loginv1.RequestNonceResponse, error) {
	return &loginv1.RequestNonceResponse{Nonce: "nonce-1"}, nil
}

func (loginProbe) AuthenticateSocial(context.Context, *loginv1.AuthenticateSocialRequest) (*loginv1.AuthenticateResponse, error) {
	return nil, status.Error(codes.PermissionDenied, "bad token")
}

type probeExt struct{}

func (probeExt) Name() string                                  { return "probe" }
func (probeExt) Migrations() []lockers.Migration               { return nil }
func (probeExt) Start(context.Context, lockers.HostDeps) error { return nil }
func (probeExt) Stop(context.Context) error                    { return nil }
func (probeExt) Register(r lockers.Registrar) error {
	r.GRPC(&loginv1.Login_ServiceDesc, loginProbe{})
	return nil
}

func TestClientUnaryCallsAgainstHost(t *testing.T) {
	srv := Start(t, probeExt{})
	c := NewClient(srv.URL)
	ctx := context.Background()

	var ok loginv1.RequestNonceResponse
	if err := c.Call(ctx, "com.latenighthack.social.login.v1.Login/RequestNonce", &loginv1.RequestNonceRequest{}, &ok); err != nil || ok.Nonce != "nonce-1" {
		t.Fatalf("ok call: %v %v", err, &ok)
	}
	err := c.Call(ctx, "/com.latenighthack.social.login.v1.Login/AuthenticateSocial", &loginv1.AuthenticateSocialRequest{}, &loginv1.AuthenticateResponse{})
	var re *Error
	if !errors.As(err, &re) || re.Code != codes.PermissionDenied || re.HTTPStatus != 403 || !strings.Contains(re.Message, "bad token") {
		t.Fatalf("error call: %#v", err)
	}
	if CodeOf(err) != codes.PermissionDenied || CodeOf(nil) != codes.OK {
		t.Fatal("CodeOf")
	}
	err = c.Call(ctx, "com.latenighthack.social.login.v1.Login/NoSuchMethod", &loginv1.RequestNonceRequest{}, nil)
	if CodeOf(err) != codes.Unimplemented && CodeOf(err) != codes.NotFound {
		t.Fatalf("unknown method: %v", err)
	}
	if err := c.Call(ctx, "bogus", nil, nil); err == nil {
		t.Fatal("malformed method accepted")
	}
}
