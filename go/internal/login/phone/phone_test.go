package phone

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestNormalize(t *testing.T) {
	same := [][2]string{
		{"+1 415-555-0123", ""}, {"(415) 555-0123", "US"}, {"4155550123", "us"}, {"+14155550123", "GB"}, {" +1 (415) 555 0123 ", ""},
	}
	for _, c := range same {
		got, err := Normalize(c[0], c[1])
		if err != nil || got != "+14155550123" {
			t.Fatalf("%q/%q: %q %v", c[0], c[1], got, err)
		}
	}
	if got, err := Normalize("020 7946 0958", "GB"); err != nil || got != "+442079460958" {
		t.Fatalf("GB national: %q %v", got, err)
	}
	for _, c := range [][2]string{{"", "US"}, {"12", "US"}, {"4155550123", ""}, {"4155550123", "USA"}, {"+1 555", ""}, {"not a number", "US"}, {strings.Repeat("1", 80), "US"}, {"+999 1234567", ""}} {
		if got, err := Normalize(c[0], c[1]); err == nil {
			t.Fatalf("%q/%q accepted as %q", c[0], c[1], got)
		}
	}
}

func TestCodes(t *testing.T) {
	seen := map[string]bool{}
	for range 200 {
		c, err := NewCode()
		if err != nil || len(c) != CodeDigits || strings.Trim(c, "0123456789") != "" {
			t.Fatalf("code %q %v", c, err)
		}
		seen[c] = true
	}
	if len(seen) < 190 {
		t.Fatal("codes are not random")
	}
	salt := []byte("0123456789abcdef")
	h := HashCode(salt, "123456")
	if !CodeMatches(salt, h, "123456") || CodeMatches(salt, h, "123457") || CodeMatches([]byte("other-salt-00000"), h, "123456") {
		t.Fatal("hash compare")
	}
	if Label("+14155550123") != "•••• 23" {
		t.Fatal("label")
	}
}

func TestTwilio(t *testing.T) {
	var got url.Values
	var user, pass, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got, _ = url.ParseQuery(string(body))
		user, pass, _ = r.BasicAuth()
		path = r.URL.Path
		if got.Get("To") == "+10000000000" {
			w.WriteHeader(400)
			return
		}
		w.WriteHeader(201)
	}))
	defer srv.Close()
	tw, err := NewTwilio("AC123", "secret", "+15550001111")
	if err != nil {
		t.Fatal(err)
	}
	tw.BaseURL = srv.URL
	if err := tw.Send(context.Background(), "+14155550123", Message("654321")); err != nil {
		t.Fatal(err)
	}
	if path != "/2010-04-01/Accounts/AC123/Messages.json" || user != "AC123" || pass != "secret" ||
		got.Get("To") != "+14155550123" || got.Get("From") != "+15550001111" || !strings.Contains(got.Get("Body"), "654321") {
		t.Fatalf("request %s %v", path, got)
	}
	err = tw.Send(context.Background(), "+10000000000", Message("654321"))
	if err == nil || strings.Contains(err.Error(), "654321") || strings.Contains(err.Error(), "+10000000000") {
		t.Fatalf("failure must not echo the number or code: %v", err)
	}
	if _, err := NewTwilio("", "x", "y"); err == nil {
		t.Fatal("missing sid accepted")
	}
	d := NewDevSink()
	_ = d.Send(context.Background(), "+1", Message("111222"))
	if d.LastCode("+1") != "111222" || d.LastCode("+2") != "" {
		t.Fatal("dev sink")
	}
}
