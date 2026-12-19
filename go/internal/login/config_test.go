package login

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/latenighthack/social/go/internal/login/passkey"
	"github.com/latenighthack/social/go/internal/login/phone"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

var prodKey = base64.StdEncoding.EncodeToString(make([]byte, 32))

func prodEnv(extra map[string]string) map[string]string {
	m := map[string]string{
		"LOGIN_AUDIENCE":         "login.v2:prod.example",
		"LOGIN_IDENTIFIER_KEY":   prodKey,
		"LOGIN_GOOGLE_AUDIENCES": "client-1, client-2",
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

// Mirrors Kotlin SecureDefaultsRegressionTest / DeploymentConfigurationRegressionTest: production
// refuses insecure or incomplete configuration; only explicit development mode relaxes it.
func TestSecureDefaults(t *testing.T) {
	refuse := map[string]map[string]string{
		"nothing at all":         {},
		"missing audience":       prodEnv(map[string]string{"LOGIN_AUDIENCE": ""}),
		"missing identifier key": prodEnv(map[string]string{"LOGIN_IDENTIFIER_KEY": ""}),
		"short identifier key":   prodEnv(map[string]string{"LOGIN_IDENTIFIER_KEY": base64.StdEncoding.EncodeToString(make([]byte, 16))}),
		"no provider":            prodEnv(map[string]string{"LOGIN_GOOGLE_AUDIENCES": ""}),
		"dev sms sink":           prodEnv(map[string]string{"LOGIN_SMS_PROVIDER": "dev"}),
		"unknown sms provider":   prodEnv(map[string]string{"LOGIN_SMS_PROVIDER": "pigeon"}),
		"twilio without creds":   prodEnv(map[string]string{"LOGIN_SMS_PROVIDER": "twilio"}),
		"passkey without RP ID":  prodEnv(map[string]string{"LOGIN_PASSKEY_ORIGINS": "https://app.example"}),
		"passkey without origin": prodEnv(map[string]string{"LOGIN_PASSKEY_RP_ID": "app.example"}),
		"http passkey origin":    prodEnv(map[string]string{"LOGIN_PASSKEY_RP_ID": "app.example", "LOGIN_PASSKEY_ORIGINS": "http://app.example"}),
		"http jwks":              prodEnv(map[string]string{"LOGIN_GOOGLE_JWKS_URL": "http://127.0.0.1/jwks"}),
		"jwks without audience":  prodEnv(map[string]string{"LOGIN_APPLE_JWKS_URL": "https://example/jwks"}),
		"bad dev flag":           prodEnv(map[string]string{"LOGIN_DEVELOPMENT_MODE": "yes"}),
		"bad budget":             prodEnv(map[string]string{"LOGIN_GLOBAL_BUDGET_PER_MINUTE": "-1"}),
		"previous key clash":     prodEnv(map[string]string{"LOGIN_PREVIOUS_IDENTIFIER_KEYS": "1:" + prodKey}),
		"previous key malformed": prodEnv(map[string]string{"LOGIN_PREVIOUS_IDENTIFIER_KEYS": "abc"}),
	}
	for name, m := range refuse {
		t.Run(name, func(t *testing.T) {
			if _, err := ConfigFromEnv(env(m)); err == nil {
				t.Fatal("accepted")
			}
		})
	}

	cfg, err := ConfigFromEnv(env(prodEnv(map[string]string{
		"LOGIN_APPLE_AUDIENCES":          "com.example.app",
		"LOGIN_SMS_PROVIDER":             "twilio",
		"LOGIN_TWILIO_ACCOUNT_SID":       "AC1",
		"LOGIN_TWILIO_AUTH_TOKEN":        "tok",
		"LOGIN_TWILIO_FROM":              "+15550000000",
		"LOGIN_PASSKEY_RP_ID":            "app.example",
		"LOGIN_PASSKEY_ORIGINS":          "https://app.example, android:apk-key-hash:abc",
		"LOGIN_IDENTIFIER_KEY_VERSION":   "3",
		"LOGIN_PREVIOUS_IDENTIFIER_KEYS": "2:" + prodKey,
	})))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DevelopmentMode || cfg.GlobalBudgetPerMinute != 240 || cfg.AccountBudgetPerMinute != 60 || cfg.Apple == nil ||
		len(cfg.Google.Audiences) != 2 || cfg.Passkey.RPID != "app.example" || len(cfg.Passkey.Origins) != 2 || cfg.IdentifierKeyVersion != 3 {
		t.Fatalf("production config: %+v", cfg)
	}
	if _, ok := cfg.Phone.Sender.(*phone.Twilio); !ok {
		t.Fatal("twilio sender")
	}
	if _, err := New(cfg); err != nil {
		t.Fatal(err)
	}

	// Development mode alone boots (with defaults) and allows the dev SMS sink.
	dev, err := ConfigFromEnv(env(map[string]string{"LOGIN_DEVELOPMENT_MODE": "true", "LOGIN_SMS_PROVIDER": "dev", "LOGIN_PASSKEY_RP_NAME": "Dev"}))
	if err != nil {
		t.Fatal(err)
	}
	if dev.Audience != DevelopmentAudience || len(dev.IdentifierKey) != 32 || dev.Passkey.RPID != "localhost" || !strings.HasPrefix(dev.Passkey.Origins[0], "https://") {
		t.Fatalf("dev defaults: %+v", dev)
	}
	if _, ok := dev.Phone.Sender.(*phone.DevSink); !ok {
		t.Fatal("dev sink")
	}
	if _, err := ConfigFromEnv(env(map[string]string{"LOGIN_DEVELOPMENT_MODE": "true"})); err != nil {
		t.Fatalf("dev mode with no providers: %v", err)
	}

	// Direct Config use gets the same checks.
	if _, err := New(Config{Audience: "a", IdentifierKey: make([]byte, 32), Passkey: &passkey.Config{RPID: "x.example", Origins: []string{"http://x.example"}}}); err == nil {
		t.Fatal("New accepted an http origin in production")
	}
	if _, err := New(Config{Audience: "a", IdentifierKey: make([]byte, 32), Phone: &PhoneConfig{}}); err == nil {
		t.Fatal("New accepted phone without a sender")
	}
}
