// Package rooms is the Go port of the Social rooms Join service (server-mediated group invite
// codes). It is a host.Extension: it owns its tables, mounts the Join gRPC service, and needs no
// background work. Expiry is checked lazily: an expired code reads as unknown (INVALID_CODE) and its
// rows are deleted when a join or revoke encounters it; there is no periodic cleanup.
package rooms

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"

	roomsv1 "github.com/latenighthack/social/go/gen/rooms/v1"
	"github.com/latenighthack/social/go/internal/host"
)

// Config configures the extension.
type Config struct {
	// MasterKey is the 32-byte AES key invite-code records are encrypted under at rest.
	MasterKey []byte
	// DevelopmentMode, only when true and MasterKey is empty, selects the fixed development key
	// (32 bytes of 0x52). It must never be set in production.
	DevelopmentMode bool
}

// ConfigFromEnv mirrors RoomsServerExtensionFactory: ROOMS_MASTER_KEY is a base64 32-byte key and
// ROOMS_DEVELOPMENT_MODE=true (case-insensitive) permits the development default.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	cfg := Config{DevelopmentMode: strings.EqualFold(getenv("ROOMS_DEVELOPMENT_MODE"), "true")}
	if s := getenv("ROOMS_MASTER_KEY"); s != "" {
		key, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			return Config{}, fmt.Errorf("ROOMS_MASTER_KEY: %w", err)
		}
		cfg.MasterKey = key
	}
	return cfg, nil
}

var developmentKey = func() []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = 0x52
	}
	return k
}()

// Extension implements host.Extension.
type Extension struct {
	masterKey []byte
	svc       *service
	mu        sync.Mutex
	stopped   bool
}

var _ host.Extension = (*Extension)(nil)

// New validates cfg. A missing key is an error unless DevelopmentMode is set.
func New(cfg Config) (*Extension, error) {
	key := cfg.MasterKey
	if len(key) == 0 {
		if !cfg.DevelopmentMode {
			return nil, errors.New("rooms: ROOMS_MASTER_KEY is required")
		}
		key = developmentKey
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("rooms: master key must be 32 bytes, got %d", len(key))
	}
	key = append([]byte(nil), key...)
	return &Extension{masterKey: key, svc: &service{masterKey: key}}, nil
}

func (e *Extension) Name() string { return "rooms" }

func (e *Extension) Migrations() []host.Migration {
	return []host.Migration{{
		Version: 1,
		Name:    "invite_codes",
		SQL: map[host.Dialect]string{
			host.SQLite: `
CREATE TABLE rooms_invite_codes (
  lookup_key BLOB NOT NULL PRIMARY KEY,
  ciphertext BLOB NOT NULL
);
CREATE TABLE rooms_invite_code_uses (
  lookup_key BLOB NOT NULL REFERENCES rooms_invite_codes(lookup_key) ON DELETE CASCADE,
  use_seq INTEGER NOT NULL,
  used_at_millis INTEGER NOT NULL,
  PRIMARY KEY (lookup_key, use_seq)
);`,
			host.Postgres: `
CREATE TABLE rooms_invite_codes (
  lookup_key BYTEA NOT NULL PRIMARY KEY,
  ciphertext BYTEA NOT NULL
);
CREATE TABLE rooms_invite_code_uses (
  lookup_key BYTEA NOT NULL REFERENCES rooms_invite_codes(lookup_key) ON DELETE CASCADE,
  use_seq BIGINT NOT NULL,
  used_at_millis BIGINT NOT NULL,
  PRIMARY KEY (lookup_key, use_seq)
);`,
		},
	}, {
		Version: 2,
		Name:    "invite_code_use_invitee",
		SQL: map[host.Dialect]string{
			host.SQLite: `
ALTER TABLE rooms_invite_code_uses ADD COLUMN invitee_hash BLOB;
CREATE UNIQUE INDEX rooms_invite_code_uses_invitee ON rooms_invite_code_uses(lookup_key, invitee_hash);`,
			host.Postgres: `
ALTER TABLE rooms_invite_code_uses ADD COLUMN invitee_hash BYTEA;
CREATE UNIQUE INDEX rooms_invite_code_uses_invitee ON rooms_invite_code_uses(lookup_key, invitee_hash);`,
		},
	}}
}

func (e *Extension) Register(r host.Registrar) error {
	r.GRPC(&roomsv1.Join_ServiceDesc, e.svc)
	return nil
}

func (e *Extension) Start(_ context.Context, deps host.HostDeps) error {
	if deps.DB == nil || deps.Clock == nil {
		return errors.New("rooms: host must provide DB and Clock")
	}
	e.svc.bind(deps)
	return nil
}

func (e *Extension) Stop(context.Context) error { return nil }
