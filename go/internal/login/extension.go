// Package login is the Go login.v2 server (docs/go/login-v2.md): a non-custodial, multi-method
// login composed into the Lockers host as the `login` extension. Login proves control of an Apple,
// Google, phone, passkey or recovery-code method and returns only ciphertext (the account's one encrypted keyring
// and its root wrappers). The server never holds anything that decrypts anything.
//
// Every RPC runs in host transactions on the shared database; uniqueness rules are SQL
// constraints. Nonces, tickets, ceremonies, challenges and rate-limit windows expire lazily on
// read. Rows nobody reads again are removed by a one-shot Wake.Schedule at the earliest known
// deadline (plus a grace period); there is no periodic work.
package login

import (
	"context"
	"errors"
	"log/slog"
	"time"

	loginv2 "github.com/latenighthack/social/go/gen/login/v2"
	"github.com/latenighthack/social/go/internal/host"
	"github.com/latenighthack/social/go/internal/login/oidc"
	"github.com/latenighthack/social/go/internal/login/passkey"
)

// Extension implements host.Extension.
type Extension struct {
	svc *service
}

var _ host.Extension = (*Extension)(nil)

// New validates cfg and builds the configured providers.
func New(cfg Config) (*Extension, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	s := &service{cfg: cfg, log: logger.With("component", "login")}
	now := func() time.Time { return s.now() }
	for kind, o := range map[loginv2.MethodKind]*OIDCConfig{loginv2.MethodKind_METHOD_KIND_APPLE: cfg.Apple, loginv2.MethodKind_METHOD_KIND_GOOGLE: cfg.Google} {
		if o == nil {
			continue
		}
		oc := oidc.Config{Audiences: o.Audiences, JWKSURL: o.JWKSURL, HTTPClient: cfg.HTTPClient, Now: now}
		if kind == loginv2.MethodKind_METHOD_KIND_APPLE {
			oc.Issuers = []string{oidc.AppleIssuer}
			if oc.JWKSURL == "" {
				oc.JWKSURL = oidc.AppleJWKSURL
			}
		} else {
			oc.Issuers = []string{oidc.GoogleIssuer, oidc.GoogleIssuerShort}
			if oc.JWKSURL == "" {
				oc.JWKSURL = oidc.GoogleJWKSURL
			}
		}
		v, err := oidc.New(oc)
		if err != nil {
			return nil, err
		}
		if s.oidc == nil {
			s.oidc = map[loginv2.MethodKind]*oidc.Verifier{}
		}
		s.oidc[kind] = v
	}
	if cfg.Phone != nil {
		s.sms = cfg.Phone.Sender
	}
	if cfg.Passkey != nil {
		rp, err := passkey.New(*cfg.Passkey)
		if err != nil {
			return nil, err
		}
		s.rp = rp
	}
	return &Extension{svc: s}, nil
}

func (e *Extension) Name() string { return "login" }

func (e *Extension) Register(r host.Registrar) error {
	r.GRPC(&loginv2.Login_ServiceDesc, e.svc)
	return nil
}

func (e *Extension) Start(ctx context.Context, deps host.HostDeps) error {
	if deps.DB == nil || deps.Clock == nil || deps.Wake == nil {
		return errors.New("login: host must provide DB, Clock and Wake")
	}
	return e.svc.start(ctx, deps)
}

func (e *Extension) Stop(context.Context) error {
	e.svc.stop()
	return nil
}

func (e *Extension) Migrations() []host.Migration {
	return []host.Migration{{
		Version: 1,
		Name:    "login_v2",
		SQL: map[host.Dialect]string{
			host.SQLite:   schema("BLOB", "INTEGER"),
			host.Postgres: schema("BYTEA", "BIGINT"),
		},
	}, {
		Version: 2,
		Name:    "login_v2_recovery_code",
		SQL: map[host.Dialect]string{
			host.SQLite:   recoveryCodeSchema,
			host.Postgres: recoveryCodeSchema,
		},
	}}
}

// recoveryCodeSchema makes "at most one recovery code per account" a database rule (docs/go/
// login-v2.md §5.12): a partial unique index over the account's METHOD_KIND_RECOVERY_CODE (6)
// methods. Its lookup id is an ordinary (kind, subject) row, so login_methods_kind_subject already
// makes each lookup id belong to one account. Both dialects accept the same statement.
const recoveryCodeSchema = `
CREATE UNIQUE INDEX login_methods_one_recovery_code ON login_methods(account_id) WHERE kind = 6;`

// schema is the login.v2 store (docs/go/login-v2.md §6). The UNIQUE / PRIMARY KEY constraints are
// the authority for "one subject, one account", "one wrapper per (account, unlock id)" and "one
// keyring per account" (the keyring lives on the account row). A passkey credential id is a
// METHOD_KIND_PASSKEY subject, so (kind, subject) also makes credential ids unique. Subjects and
// phone numbers are stored only as keyed HMACs (identity.go); no column holds a plaintext
// identifier.
func schema(blob, integer string) string {
	return `
CREATE TABLE login_accounts (
  account_id ` + blob + ` NOT NULL PRIMARY KEY,
  created_at_millis ` + integer + ` NOT NULL,
  updated_at_millis ` + integer + ` NOT NULL,
  keyring_revision ` + integer + ` NOT NULL,
  keyring_root_generation ` + integer + ` NOT NULL,
  keyring_format_version ` + integer + ` NOT NULL,
  keyring_ciphertext ` + blob + ` NOT NULL
);
CREATE TABLE login_methods (
  method_id ` + blob + ` NOT NULL PRIMARY KEY,
  account_id ` + blob + ` NOT NULL REFERENCES login_accounts(account_id),
  kind ` + integer + ` NOT NULL,
  subject ` + blob + ` NOT NULL,
  subject_key_version ` + integer + ` NOT NULL,
  label TEXT NOT NULL,
  created_at_millis ` + integer + ` NOT NULL,
  last_used_at_millis ` + integer + ` NOT NULL,
  passkey ` + blob + `,
  CONSTRAINT login_methods_kind_subject UNIQUE (kind, subject)
);
CREATE INDEX login_methods_account ON login_methods(account_id);
CREATE TABLE login_wrappers (
  account_id ` + blob + ` NOT NULL REFERENCES login_accounts(account_id),
  unlock_id ` + blob + ` NOT NULL,
  kind ` + integer + ` NOT NULL,
  root_generation ` + integer + ` NOT NULL,
  format_version ` + integer + ` NOT NULL,
  kek_hint ` + blob + ` NOT NULL,
  ciphertext ` + blob + ` NOT NULL,
  created_at_millis ` + integer + ` NOT NULL,
  updated_at_millis ` + integer + ` NOT NULL,
  PRIMARY KEY (account_id, unlock_id)
);
CREATE TABLE login_nonces (
  nonce_hash ` + blob + ` NOT NULL PRIMARY KEY,
  purpose ` + integer + ` NOT NULL,
  expiry_millis ` + integer + ` NOT NULL
);
CREATE INDEX login_nonces_expiry ON login_nonces(expiry_millis);
CREATE TABLE login_phone_challenges (
  phone_hash ` + blob + ` NOT NULL PRIMARY KEY,
  code_hash ` + blob + `,
  salt ` + blob + `,
  expiry_millis ` + integer + ` NOT NULL,
  attempts_remaining ` + integer + ` NOT NULL,
  last_sent_at_millis ` + integer + ` NOT NULL,
  send_window_started_at_millis ` + integer + ` NOT NULL,
  sends_in_window ` + integer + ` NOT NULL
);
CREATE TABLE login_bind_tickets (
  ticket_hash ` + blob + ` NOT NULL PRIMARY KEY,
  kind ` + integer + ` NOT NULL,
  subject ` + blob + ` NOT NULL,
  subject_key_version ` + integer + ` NOT NULL,
  method_id ` + blob + ` NOT NULL,
  label TEXT NOT NULL,
  passkey ` + blob + `,
  expiry_millis ` + integer + ` NOT NULL,
  consumed_by_account_id ` + blob + `,
  consumed_result ` + integer + ` NOT NULL DEFAULT 0,
  consumed_at_millis ` + integer + ` NOT NULL DEFAULT 0,
  consumed_method ` + blob + `
);
CREATE INDEX login_bind_tickets_expiry ON login_bind_tickets(expiry_millis);
CREATE TABLE login_passkey_ceremonies (
  ceremony_hash ` + blob + ` NOT NULL PRIMARY KEY,
  type ` + integer + ` NOT NULL,
  session_data ` + blob + ` NOT NULL,
  user_handle ` + blob + `,
  prf_salt ` + blob + `,
  display_name TEXT NOT NULL,
  expiry_millis ` + integer + ` NOT NULL
);
CREATE INDEX login_passkey_ceremonies_expiry ON login_passkey_ceremonies(expiry_millis);
CREATE TABLE login_rate_limits (
  bucket ` + blob + ` NOT NULL PRIMARY KEY,
  window_started_at_millis ` + integer + ` NOT NULL,
  count ` + integer + ` NOT NULL
);`
}
