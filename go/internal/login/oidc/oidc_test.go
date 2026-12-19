package oidc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/latenighthack/social/go/socialtest"
)

func TestVerifierFetchesOnlyOnUnknownKid(t *testing.T) {
	iss := socialtest.NewIssuer(t, socialtest.Google)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	iss.Now = func() time.Time { return now }
	var fetches atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		resp, err := http.Get(iss.JWKSURL())
		if err != nil {
			w.WriteHeader(502)
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(func() []byte { b := make([]byte, 1<<16); n, _ := resp.Body.Read(b); return b[:n] }())
	}))
	defer proxy.Close()
	v, err := New(Config{Issuers: []string{GoogleIssuer}, Audiences: []string{"aud"}, JWKSURL: proxy.URL, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for range 5 {
		c, err := v.Verify(ctx, iss.Mint(socialtest.Claims{Aud: "aud", Sub: "s", Nonce: "n", Email: "e@x"}))
		if err != nil || c.Subject != "s" || c.Nonce != "n" || c.Email != "e@x" {
			t.Fatalf("%v %v", c, err)
		}
	}
	if fetches.Load() != 1 {
		t.Fatalf("fetches %d, want 1 (cached by kid)", fetches.Load())
	}
	// Time passing alone never refetches.
	now = now.Add(48 * time.Hour)
	if _, err := v.Verify(ctx, iss.Mint(socialtest.Claims{Aud: "aud", Sub: "s"})); err != nil || fetches.Load() != 1 {
		t.Fatalf("timer-like refetch: %d %v", fetches.Load(), err)
	}
	_ = iss.Rotate("k2")
	if _, err := v.Verify(ctx, iss.Mint(socialtest.Claims{Aud: "aud", Sub: "s"})); err != nil || fetches.Load() != 2 {
		t.Fatalf("unknown kid should refetch once: %d %v", fetches.Load(), err)
	}
	_ = iss.Rotate("k3")
	if _, err := v.Verify(ctx, iss.Mint(socialtest.Claims{Aud: "aud", Sub: "s"})); !errors.Is(err, ErrUnauthorized) || fetches.Load() != 2 {
		t.Fatalf("refetch must be rate limited: %d %v", fetches.Load(), err)
	}
	// A forged unknown kid cannot drive fetches either.
	for range 10 {
		_, _ = v.Verify(ctx, "eyJhbGciOiJSUzI1NiIsImtpZCI6ImJvZ3VzIn0.e30.AAAA")
	}
	if fetches.Load() != 2 {
		t.Fatalf("bogus kids caused fetches: %d", fetches.Load())
	}
	if _, err := New(Config{Issuers: []string{GoogleIssuer}, JWKSURL: "x"}); err == nil {
		t.Fatal("no audiences accepted")
	}
}
