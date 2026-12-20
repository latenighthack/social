package content

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/latenighthack/social/go/internal/host"
)

// Object states. A reserved object accepts uploads; finalizing means the verified version has been
// recorded and promotion may or may not have happened; ready is resolvable and immutable.
const (
	stateReserved   = "reserved"
	stateFinalizing = "finalizing"
	stateReady      = "ready"

	kindLegacy = "legacy"
	kindAsset  = "asset"
)

const schema = `
CREATE TABLE content_objects (
  asset_id        TEXT    NOT NULL,
  variant         TEXT    NOT NULL,
  kind            TEXT    NOT NULL,
  class           TEXT    NOT NULL,
  owner           TEXT    NOT NULL,
  state           TEXT    NOT NULL,
  binding         TEXT    NOT NULL,
  staging_key     TEXT    NOT NULL,
  final_key       TEXT    NOT NULL,
  object_version  TEXT    NOT NULL,
  mime_type       TEXT    NOT NULL,
  declared_size   BIGINT  NOT NULL,
  size            BIGINT  NOT NULL,
  expected_sha256 TEXT    NOT NULL,
  sha256          TEXT    NOT NULL,
  token_hash      TEXT    NOT NULL,
  expires_at      BIGINT  NOT NULL,
  created_at      BIGINT  NOT NULL,
  PRIMARY KEY (asset_id, variant)
);
CREATE INDEX content_objects_expiry ON content_objects (expires_at);
`

// record is one persisted object variant. Hashes are lower-case hex. No column names or links an
// account: an asset is bound only to the commitment to its client-held upload secret.
type record struct {
	AssetID, Variant, Kind, Class, State   string
	Binding, StagingKey, FinalKey, Version string
	MimeType                               string
	DeclaredSize, Size                     int64
	ExpectedSHA, SHA, TokenHash            string
	ExpiresAt, CreatedAt                   int64
	UploadCommitment                       string // "" for legacy rows
}

const columns = `asset_id, variant, kind, class, state, binding, staging_key, final_key, object_version,
 mime_type, declared_size, size, expected_sha256, sha256, token_hash, expires_at, created_at, upload_commitment`

func (r *record) args() []any {
	return []any{r.AssetID, r.Variant, r.Kind, r.Class, r.State, r.Binding, r.StagingKey, r.FinalKey, r.Version,
		r.MimeType, r.DeclaredSize, r.Size, r.ExpectedSHA, r.SHA, r.TokenHash, r.ExpiresAt, r.CreatedAt, r.UploadCommitment}
}

func (r *record) dest() []any {
	return []any{&r.AssetID, &r.Variant, &r.Kind, &r.Class, &r.State, &r.Binding, &r.StagingKey, &r.FinalKey, &r.Version,
		&r.MimeType, &r.DeclaredSize, &r.Size, &r.ExpectedSHA, &r.SHA, &r.TokenHash, &r.ExpiresAt, &r.CreatedAt, &r.UploadCommitment}
}

// queryer is satisfied by host.Tx and *sql.DB.
type queryer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type db struct {
	host    host.DB
	dialect host.Dialect
}

// rebind rewrites ? placeholders as $n for PostgreSQL.
func (d db) rebind(q string) string {
	if d.dialect != host.Postgres {
		return q
	}
	var b strings.Builder
	n := 0
	for _, c := range q {
		if c == '?' {
			n++
			b.WriteString("$" + strconv.Itoa(n))
		} else {
			b.WriteRune(c)
		}
	}
	return b.String()
}

func (d db) get(ctx context.Context, q queryer, assetID, variant string) (*record, error) {
	var r record
	err := q.QueryRowContext(ctx, d.rebind(`SELECT `+columns+` FROM content_objects WHERE asset_id = ? AND variant = ?`), assetID, variant).Scan(r.dest()...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (d db) insert(ctx context.Context, q queryer, r *record) error {
	_, err := q.ExecContext(ctx, d.rebind(`INSERT INTO content_objects (`+columns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`), r.args()...)
	return err
}

// update runs a conditional update and reports whether a row changed.
func (d db) update(ctx context.Context, q queryer, set string, setArgs []any, assetID, variant, fromState string) (bool, error) {
	res, err := q.ExecContext(ctx, d.rebind(`UPDATE content_objects SET `+set+` WHERE asset_id = ? AND variant = ? AND state = ?`),
		append(setArgs, assetID, variant, fromState)...)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (d db) deleteIfState(ctx context.Context, assetID, variant, state string) error {
	_, err := d.host.Raw().ExecContext(ctx, d.rebind(`DELETE FROM content_objects WHERE asset_id = ? AND variant = ? AND state = ?`), assetID, variant, state)
	return err
}

// usage is the quota view: ready bytes plus the declared size of live (unexpired) reservations.
func (d db) usage(ctx context.Context, q queryer, nowMs int64) (count int, bytes int64, err error) {
	err = q.QueryRowContext(ctx, d.rebind(`SELECT COUNT(*), COALESCE(SUM(CASE WHEN state = 'ready' THEN size ELSE declared_size END), 0)
 FROM content_objects WHERE state = 'ready' OR expires_at > ?`), nowMs).Scan(&count, &bytes)
	return
}

// due lists rows whose deadline passed and that still need cleanup or reconciliation.
func (d db) due(ctx context.Context, cutoffMs int64, limit int) ([]record, error) {
	rows, err := d.host.Raw().QueryContext(ctx, d.rebind(`SELECT `+columns+` FROM content_objects
 WHERE expires_at <= ? AND (state <> 'ready' OR staging_key <> '') ORDER BY expires_at LIMIT `+strconv.Itoa(limit)), cutoffMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []record
	for rows.Next() {
		var r record
		if err := rows.Scan(r.dest()...); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// nextDeadline is the earliest deadline among rows that still need cleanup; ok is false when none.
func (d db) nextDeadline(ctx context.Context) (ms int64, ok bool, err error) {
	var v sql.NullInt64
	err = d.host.Raw().QueryRowContext(ctx, `SELECT MIN(expires_at) FROM content_objects WHERE state <> 'ready' OR staging_key <> ''`).Scan(&v)
	return v.Int64, v.Valid, err
}

// uploadPseudonym drops the account-derived owner column and binds assets to the commitment to a
// client-held per-asset upload secret instead. Reservations made before it have no commitment and
// can no longer be finalized; they expire as usual. Finalized assets keep resolving.
const uploadPseudonym = `
ALTER TABLE content_objects DROP COLUMN owner;
ALTER TABLE content_objects ADD COLUMN upload_commitment TEXT NOT NULL DEFAULT '';
`

func migrations() []host.Migration {
	return []host.Migration{
		{Version: 1, Name: "content_objects", SQL: map[host.Dialect]string{host.SQLite: schema, host.Postgres: schema}},
		{Version: 2, Name: "content_upload_pseudonym", SQL: map[host.Dialect]string{host.SQLite: uploadPseudonym, host.Postgres: uploadPseudonym}},
	}
}

var errQuota = fmt.Errorf("content storage quota exhausted")
