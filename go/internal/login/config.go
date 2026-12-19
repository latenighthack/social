package login

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/latenighthack/social/go/internal/login/passkey"
	"github.com/latenighthack/social/go/internal/login/phone"
)

// DevelopmentAudience is the audience used in development mode when none is configured.
const DevelopmentAudience = "login.v2:development"

// developmentIdentifierKey is the fixed identifier key development mode falls back to.
var developmentIdentifierKey = bytes.Repeat([]byte{0x4c}, 32)

// Defaults from docs/go/login-v2.md §5.11.
const (
	DefaultGlobalBudgetPerMinute  = 240
	DefaultAccountBudgetPerMinute = 60
)

// Config configures the login extension. A provider is enabled only when its section is set.
type Config struct {
	// DevelopmentMode relaxes the production checks in Validate. Never set it in production.
	DevelopmentMode bool
	// Audience is AccountAuthorization.audience for this deployment (e.g. "login.v2:slowpost.example").
	Audience string

	// IdentifierKey (32 bytes) keys the HMAC that replaces provider subjects and phone numbers at
	// rest. Required outside development mode. IdentifierKeyVersion (default 1) is stored beside
	// each identifier; PreviousIdentifierKeys (version -> key) are tried on lookup and re-keyed.
	IdentifierKey          []byte
	IdentifierKeyVersion   int
	PreviousIdentifierKeys map[int][]byte

	Apple, Google *OIDCConfig
	Phone         *PhoneConfig
	Passkey       *passkey.Config

	// GlobalBudgetPerMinute caps anonymous requests across replicas. Zero means 240.
	GlobalBudgetPerMinute int
	// AccountBudgetPerMinute caps signed requests per account. Zero means 60.
	AccountBudgetPerMinute int

	// HTTPClient fetches JWKS documents. Nil means a client with a 5 s timeout.
	HTTPClient *http.Client
	// Logger receives operational events only (never proofs, tokens, codes, tickets, wrappers,
	// keyrings or PRF data). Nil means slog.Default().
	Logger *slog.Logger
}

// OIDCConfig enables Apple or Google sign-in.
type OIDCConfig struct {
	// Audiences is the accepted client-id list. Required.
	Audiences []string
	// JWKSURL overrides the provider's key endpoint (tests, development). Empty means the real one.
	JWKSURL string
}

// PhoneConfig enables phone OTP.
type PhoneConfig struct {
	Sender phone.Sender
}

func (c *Config) providers() int {
	n := 0
	for _, on := range []bool{c.Apple != nil, c.Google != nil, c.Phone != nil, c.Passkey != nil} {
		if on {
			n++
		}
	}
	return n
}

// Validate applies the secure defaults: outside development mode a missing audience, no
// provider at all, a passkey section without an RP ID or origins, a non-https origin or JWKS URL,
// or the in-memory SMS sink is an error. It fills defaults in place.
func (c *Config) Validate() error {
	if c.Audience == "" {
		if !c.DevelopmentMode {
			return errors.New("login: LOGIN_AUDIENCE is required")
		}
		c.Audience = DevelopmentAudience
	}
	if len(c.IdentifierKey) == 0 {
		if !c.DevelopmentMode {
			return errors.New("login: LOGIN_IDENTIFIER_KEY is required")
		}
		c.IdentifierKey = developmentIdentifierKey
	}
	if len(c.IdentifierKey) != 32 {
		return errors.New("login: the identifier key must be 32 bytes")
	}
	if c.IdentifierKeyVersion == 0 {
		c.IdentifierKeyVersion = 1
	}
	if c.IdentifierKeyVersion < 0 {
		return errors.New("login: the identifier key version must be positive")
	}
	for v, k := range c.PreviousIdentifierKeys {
		if v <= 0 || v == c.IdentifierKeyVersion || len(k) != 32 {
			return fmt.Errorf("login: previous identifier key %d must be a distinct positive version with a 32-byte key", v)
		}
	}
	if c.providers() == 0 && !c.DevelopmentMode {
		return errors.New("login: no login provider is configured")
	}
	for name, o := range map[string]*OIDCConfig{"apple": c.Apple, "google": c.Google} {
		if o == nil {
			continue
		}
		auds := o.Audiences[:0:0]
		for _, a := range o.Audiences {
			if a = strings.TrimSpace(a); a != "" {
				auds = append(auds, a)
			}
		}
		if len(auds) == 0 {
			return fmt.Errorf("login: %s audiences are required", name)
		}
		o.Audiences = auds
		if o.JWKSURL != "" && !c.DevelopmentMode && !strings.HasPrefix(o.JWKSURL, "https://") {
			return fmt.Errorf("login: %s JWKS URL must be https", name)
		}
	}
	if c.Phone != nil {
		if c.Phone.Sender == nil {
			return errors.New("login: phone is enabled without an SMS sender")
		}
		if _, dev := c.Phone.Sender.(*phone.DevSink); dev && !c.DevelopmentMode {
			return errors.New("login: the development SMS sink requires development mode")
		}
	}
	if p := c.Passkey; p != nil {
		if p.RPID == "" {
			if !c.DevelopmentMode {
				return errors.New("login: LOGIN_PASSKEY_RP_ID is required for passkeys")
			}
			p.RPID = "localhost"
		}
		if len(p.Origins) == 0 {
			if !c.DevelopmentMode {
				return errors.New("login: LOGIN_PASSKEY_ORIGINS is required for passkeys")
			}
			p.Origins = []string{"https://" + p.RPID}
		}
		if !c.DevelopmentMode {
			for _, o := range p.Origins {
				if !strings.HasPrefix(o, "https://") && !strings.HasPrefix(o, "android:apk-key-hash:") {
					return fmt.Errorf("login: passkey origin %q must be https:// or android:apk-key-hash:", o)
				}
			}
		}
	}
	if c.GlobalBudgetPerMinute < 0 || c.AccountBudgetPerMinute < 0 {
		return errors.New("login: budgets must not be negative")
	}
	if c.GlobalBudgetPerMinute == 0 {
		c.GlobalBudgetPerMinute = DefaultGlobalBudgetPerMinute
	}
	if c.AccountBudgetPerMinute == 0 {
		c.AccountBudgetPerMinute = DefaultAccountBudgetPerMinute
	}
	return nil
}

// ConfigFromEnv reads:
//
//	LOGIN_DEVELOPMENT_MODE          true|false (default false)
//	LOGIN_AUDIENCE                  account-authorization audience
//	LOGIN_IDENTIFIER_KEY            base64 32-byte HMAC key for identifiers at rest
//	LOGIN_IDENTIFIER_KEY_VERSION    default 1
//	LOGIN_PREVIOUS_IDENTIFIER_KEYS  comma-separated version:base64key pairs (rotation)
//	LOGIN_APPLE_AUDIENCES           comma-separated client ids; enables Apple
//	LOGIN_APPLE_JWKS_URL            optional override
//	LOGIN_GOOGLE_AUDIENCES          comma-separated client ids; enables Google
//	LOGIN_GOOGLE_JWKS_URL           optional override
//	LOGIN_SMS_PROVIDER              twilio | dev; enables phone
//	LOGIN_TWILIO_ACCOUNT_SID, LOGIN_TWILIO_AUTH_TOKEN, LOGIN_TWILIO_FROM
//	LOGIN_PASSKEY_RP_ID             enables passkeys (with LOGIN_PASSKEY_ORIGINS)
//	LOGIN_PASSKEY_RP_NAME           display name (default: RP ID)
//	LOGIN_PASSKEY_ORIGINS           comma-separated allowed origins
//	LOGIN_GLOBAL_BUDGET_PER_MINUTE  default 240
//	LOGIN_ACCOUNT_BUDGET_PER_MINUTE default 60
//
// and validates the result (see Validate).
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	var cfg Config
	switch v := strings.ToLower(strings.TrimSpace(getenv("LOGIN_DEVELOPMENT_MODE"))); v {
	case "", "false":
	case "true":
		cfg.DevelopmentMode = true
	default:
		return Config{}, fmt.Errorf("login: LOGIN_DEVELOPMENT_MODE must be true or false")
	}
	cfg.Audience = strings.TrimSpace(getenv("LOGIN_AUDIENCE"))
	if k := strings.TrimSpace(getenv("LOGIN_IDENTIFIER_KEY")); k != "" {
		key, err := base64.StdEncoding.DecodeString(k)
		if err != nil {
			return Config{}, errors.New("login: LOGIN_IDENTIFIER_KEY must be base64")
		}
		cfg.IdentifierKey = key
	}
	if v := strings.TrimSpace(getenv("LOGIN_IDENTIFIER_KEY_VERSION")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return Config{}, errors.New("login: LOGIN_IDENTIFIER_KEY_VERSION must be a positive integer")
		}
		cfg.IdentifierKeyVersion = n
	}
	for _, item := range splitList(getenv("LOGIN_PREVIOUS_IDENTIFIER_KEYS")) {
		v, k, ok := strings.Cut(item, ":")
		n, err1 := strconv.Atoi(v)
		key, err2 := base64.StdEncoding.DecodeString(k)
		if !ok || err1 != nil || err2 != nil {
			return Config{}, errors.New("login: LOGIN_PREVIOUS_IDENTIFIER_KEYS must be version:base64 pairs")
		}
		if cfg.PreviousIdentifierKeys == nil {
			cfg.PreviousIdentifierKeys = map[int][]byte{}
		}
		cfg.PreviousIdentifierKeys[n] = key
	}
	if a := splitList(getenv("LOGIN_APPLE_AUDIENCES")); len(a) > 0 || getenv("LOGIN_APPLE_JWKS_URL") != "" {
		cfg.Apple = &OIDCConfig{Audiences: a, JWKSURL: strings.TrimSpace(getenv("LOGIN_APPLE_JWKS_URL"))}
	}
	if a := splitList(getenv("LOGIN_GOOGLE_AUDIENCES")); len(a) > 0 || getenv("LOGIN_GOOGLE_JWKS_URL") != "" {
		cfg.Google = &OIDCConfig{Audiences: a, JWKSURL: strings.TrimSpace(getenv("LOGIN_GOOGLE_JWKS_URL"))}
	}
	switch p := strings.ToLower(strings.TrimSpace(getenv("LOGIN_SMS_PROVIDER"))); p {
	case "":
	case "twilio":
		t, err := phone.NewTwilio(getenv("LOGIN_TWILIO_ACCOUNT_SID"), getenv("LOGIN_TWILIO_AUTH_TOKEN"), getenv("LOGIN_TWILIO_FROM"))
		if err != nil {
			return Config{}, fmt.Errorf("login: %w", err)
		}
		cfg.Phone = &PhoneConfig{Sender: t}
	case "dev":
		cfg.Phone = &PhoneConfig{Sender: phone.NewDevSink()}
	default:
		return Config{}, fmt.Errorf("login: unknown LOGIN_SMS_PROVIDER %q", p)
	}
	rpID, rpName, origins := strings.TrimSpace(getenv("LOGIN_PASSKEY_RP_ID")), strings.TrimSpace(getenv("LOGIN_PASSKEY_RP_NAME")), splitList(getenv("LOGIN_PASSKEY_ORIGINS"))
	if rpID != "" || rpName != "" || len(origins) > 0 {
		cfg.Passkey = &passkey.Config{RPID: rpID, RPDisplayName: rpName, Origins: origins}
	}
	for env, dst := range map[string]*int{"LOGIN_GLOBAL_BUDGET_PER_MINUTE": &cfg.GlobalBudgetPerMinute, "LOGIN_ACCOUNT_BUDGET_PER_MINUTE": &cfg.AccountBudgetPerMinute} {
		if s := strings.TrimSpace(getenv(env)); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n <= 0 {
				return Config{}, fmt.Errorf("login: %s must be a positive integer", env)
			}
			*dst = n
		}
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
