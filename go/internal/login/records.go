package login

import (
	"bytes"
	"context"
	"database/sql"
	"errors"

	loginv2 "github.com/latenighthack/social/go/gen/login/v2"
	"github.com/latenighthack/social/go/internal/host"
	"google.golang.org/protobuf/proto"
)

// nonNil keeps NOT NULL blob columns from receiving SQL NULL for an empty slice.
func nonNil(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}

// ---- accounts ----------------------------------------------------------------------------------

type accountRow struct {
	id      []byte
	keyring *loginv2.KeyringEnvelope
}

// account reads the account row, locking it on Postgres when lock is set (§6: every write that
// changes methods, wrappers or the keyring locks the account first). Nil when absent.
func (s *service) account(ctx context.Context, tx host.Tx, id []byte, lock bool) (*accountRow, error) {
	suffix := ""
	if lock {
		suffix = s.forUpdate()
	}
	k := &loginv2.KeyringEnvelope{}
	var gen, fv int64
	err := tx.QueryRowContext(ctx, s.q(`SELECT keyring_revision, keyring_root_generation, keyring_format_version, keyring_ciphertext FROM login_accounts WHERE account_id = ?`+suffix), id).
		Scan(&k.Revision, &gen, &fv, &k.Ciphertext)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	k.RootGeneration, k.FormatVersion = int32(gen), int32(fv)
	return &accountRow{id: id, keyring: k}, nil
}

// wrappers returns the account's wrappers of generation gen.
func (s *service) wrappers(ctx context.Context, tx host.Tx, account []byte, gen int32) ([]*loginv2.RootWrapper, error) {
	rows, err := tx.QueryContext(ctx, s.q(`SELECT unlock_id, kind, root_generation, format_version, kek_hint, ciphertext FROM login_wrappers WHERE account_id = ? AND root_generation = ? ORDER BY created_at_millis, unlock_id`), account, gen)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*loginv2.RootWrapper
	for rows.Next() {
		w := &loginv2.RootWrapper{}
		var kind, g, fv int64
		if err := rows.Scan(&w.UnlockId, &kind, &g, &fv, &w.KekHint, &w.Ciphertext); err != nil {
			return nil, err
		}
		w.Kind, w.RootGeneration, w.FormatVersion = loginv2.UnlockKind(kind), int32(g), int32(fv)
		out = append(out, w)
	}
	return out, rows.Err()
}

// wrappedKeyring is what a proven login may read: the keyring and all current-generation wrappers.
func (s *service) wrappedKeyring(ctx context.Context, tx host.Tx, acct *accountRow) (*loginv2.WrappedKeyring, error) {
	ws, err := s.wrappers(ctx, tx, acct.id, acct.keyring.GetRootGeneration())
	if err != nil {
		return nil, err
	}
	return &loginv2.WrappedKeyring{AccountId: acct.id, Keyring: acct.keyring, Wrappers: ws}, nil
}

func (s *service) countInt(ctx context.Context, tx host.Tx, query string, args ...any) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx, s.q(query), args...).Scan(&n)
	return n, err
}

// ---- methods -----------------------------------------------------------------------------------

type methodRow struct {
	id, account, subject []byte
	kind                 loginv2.MethodKind
	keyVersion           int64
	label                string
	created, lastUsed    int64
	passkey              *loginv2.PasskeyCredentialRecord
}

const methodCols = `method_id, account_id, kind, subject, subject_key_version, label, created_at_millis, last_used_at_millis, passkey`

func scanMethod(sc interface{ Scan(...any) error }) (*methodRow, error) {
	m := &methodRow{}
	var kind int64
	var pk []byte
	if err := sc.Scan(&m.id, &m.account, &kind, &m.subject, &m.keyVersion, &m.label, &m.created, &m.lastUsed, &pk); err != nil {
		return nil, err
	}
	m.kind = loginv2.MethodKind(kind)
	if len(pk) > 0 {
		m.passkey = &loginv2.PasskeyCredentialRecord{}
		if err := proto.Unmarshal(pk, m.passkey); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func (s *service) methodWhere(ctx context.Context, tx host.Tx, where string, args ...any) (*methodRow, error) {
	m, err := scanMethod(tx.QueryRowContext(ctx, s.q(`SELECT `+methodCols+` FROM login_methods WHERE `+where), args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return m, err
}

func (s *service) methodBySubject(ctx context.Context, tx host.Tx, kind loginv2.MethodKind, subject []byte, lock bool) (*methodRow, error) {
	suffix := ""
	if lock {
		suffix = s.forUpdate()
	}
	return s.methodWhere(ctx, tx, `kind = ? AND subject = ?`+suffix, int64(kind), subject)
}

func (s *service) methodByID(ctx context.Context, tx host.Tx, id []byte) (*methodRow, error) {
	return s.methodWhere(ctx, tx, `method_id = ?`, id)
}

func (s *service) methodsOf(ctx context.Context, tx host.Tx, account []byte) ([]*methodRow, error) {
	rows, err := tx.QueryContext(ctx, s.q(`SELECT `+methodCols+` FROM login_methods WHERE account_id = ? ORDER BY created_at_millis, method_id`), account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*methodRow
	for rows.Next() {
		m, err := scanMethod(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func marshalPasskey(p *loginv2.PasskeyCredentialRecord) ([]byte, error) {
	if p == nil {
		return nil, nil
	}
	return proto.Marshal(p)
}

// info renders a method for its owner. hasUnlock is the PRF-wrapper check for passkeys.
func (m *methodRow) info(hasUnlock bool) *loginv2.MethodInfo {
	mi := &loginv2.MethodInfo{
		MethodId:         m.id,
		Kind:             m.kind,
		Label:            m.label,
		CreatedAtMillis:  m.created,
		LastUsedAtMillis: m.lastUsed,
	}
	if m.passkey != nil {
		mi.Passkey = &loginv2.PasskeyInfo{
			CredentialId:   m.passkey.GetCredentialId(),
			HasUnlock:      hasUnlock,
			BackupEligible: m.passkey.GetBackupEligible(),
			BackupState:    m.passkey.GetBackupState(),
		}
	}
	return mi
}

// methodInfo renders m, looking up its PRF wrapper at the account's current generation.
func (s *service) methodInfo(ctx context.Context, tx host.Tx, m *methodRow, gen int32) (*loginv2.MethodInfo, error) {
	has := false
	if m.kind == loginv2.MethodKind_METHOD_KIND_PASSKEY {
		n, err := s.countInt(ctx, tx, `SELECT COUNT(*) FROM login_wrappers WHERE account_id = ? AND unlock_id = ? AND root_generation = ?`, m.account, m.id, gen)
		if err != nil {
			return nil, err
		}
		has = n > 0
	}
	return m.info(has), nil
}

// ---- wrappers ----------------------------------------------------------------------------------

// ownsWrapper reports whether a method of kind has its own wrapper (unlock_id = method_id), which
// is deleted with the method.
func ownsWrapper(kind loginv2.MethodKind) bool {
	return kind == loginv2.MethodKind_METHOD_KIND_PASSKEY || kind == loginv2.MethodKind_METHOD_KIND_RECOVERY_CODE
}

// validWrappers applies the §5.10 per-wrapper rules (except the kind-change rule, which needs the
// stored rows). owned reports whether a method-owned wrapper (PASSKEY_PRF or RECOVERY_CODE) may use
// an unlock id: it must name a method of the matching kind.
func validWrappers(ws []*loginv2.RootWrapper, gen int32, owned func(loginv2.UnlockKind, []byte) bool) bool {
	seen := map[string]bool{}
	for _, w := range ws {
		if w == nil || len(w.GetUnlockId()) != 16 || seen[string(w.GetUnlockId())] {
			return false
		}
		seen[string(w.GetUnlockId())] = true
		if w.GetRootGeneration() != gen || w.GetFormatVersion() != 1 || len(w.GetCiphertext()) != wrapperCiphertext {
			return false
		}
		switch w.GetKind() {
		case loginv2.UnlockKind_UNLOCK_KIND_PLATFORM_SECRET:
			if len(w.GetKekHint()) > maxKekHint {
				return false
			}
		case loginv2.UnlockKind_UNLOCK_KIND_PASSKEY_PRF, loginv2.UnlockKind_UNLOCK_KIND_RECOVERY_CODE:
			if len(w.GetKekHint()) != 0 || owned == nil || !owned(w.GetKind(), w.GetUnlockId()) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// kindChanges reports whether an upsert would change a stored wrapper's kind.
func (s *service) kindChanges(ctx context.Context, tx host.Tx, account []byte, ws []*loginv2.RootWrapper) (bool, error) {
	for _, w := range ws {
		var kind int64
		err := tx.QueryRowContext(ctx, s.q(`SELECT kind FROM login_wrappers WHERE account_id = ? AND unlock_id = ?`), account, w.GetUnlockId()).Scan(&kind)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return false, err
		}
		if loginv2.UnlockKind(kind) != w.GetKind() {
			return true, nil
		}
	}
	return false, nil
}

func (s *service) upsertWrappers(ctx context.Context, tx host.Tx, account []byte, ws []*loginv2.RootWrapper) error {
	now := s.nowMillis()
	for _, w := range ws {
		if _, err := tx.ExecContext(ctx, s.q(`
INSERT INTO login_wrappers(account_id, unlock_id, kind, root_generation, format_version, kek_hint, ciphertext, created_at_millis, updated_at_millis)
VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(account_id, unlock_id) DO UPDATE SET kind = excluded.kind, root_generation = excluded.root_generation,
  format_version = excluded.format_version, kek_hint = excluded.kek_hint, ciphertext = excluded.ciphertext,
  updated_at_millis = excluded.updated_at_millis`),
			account, w.GetUnlockId(), int64(w.GetKind()), int64(w.GetRootGeneration()), int64(w.GetFormatVersion()),
			nonNil(w.GetKekHint()), w.GetCiphertext(), now, now); err != nil {
			return err
		}
	}
	return nil
}

func validKeyring(k *loginv2.KeyringEnvelope) bool {
	return k != nil && k.GetFormatVersion() == 1 && len(k.GetCiphertext()) >= minKeyring && len(k.GetCiphertext()) <= maxKeyring
}

// ---- tickets -----------------------------------------------------------------------------------

type ticketRow struct {
	hash, subject, methodID []byte
	kind                    loginv2.MethodKind
	keyVersion              int64
	label                   string
	passkey                 *loginv2.PasskeyCredentialRecord
	expiry                  int64
	consumedBy              []byte
	consumedResult          loginv2.LoginResult
	consumedMethod          *loginv2.MethodInfo
}

// lockTicket reads (and on Postgres locks) a ticket by hash. Nil when absent.
func (s *service) lockTicket(ctx context.Context, tx host.Tx, hash []byte) (*ticketRow, error) {
	t := &ticketRow{hash: hash}
	var kind, result int64
	var pk, cm []byte
	err := tx.QueryRowContext(ctx, s.q(`SELECT kind, subject, subject_key_version, method_id, label, passkey, expiry_millis, consumed_by_account_id, consumed_result, consumed_method FROM login_bind_tickets WHERE ticket_hash = ?`+s.forUpdate()), hash).
		Scan(&kind, &t.subject, &t.keyVersion, &t.methodID, &t.label, &pk, &t.expiry, &t.consumedBy, &result, &cm)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t.kind, t.consumedResult = loginv2.MethodKind(kind), loginv2.LoginResult(result)
	if len(pk) > 0 {
		t.passkey = &loginv2.PasskeyCredentialRecord{}
		if err := proto.Unmarshal(pk, t.passkey); err != nil {
			return nil, err
		}
	}
	if len(cm) > 0 {
		t.consumedMethod = &loginv2.MethodInfo{}
		if err := proto.Unmarshal(cm, t.consumedMethod); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// gate applies steps 1 to 3 of §5.6 for account. done means the caller returns (result, method).
func (s *service) gate(ctx context.Context, tx host.Tx, t *ticketRow, account []byte) (done bool, result loginv2.LoginResult, method *loginv2.MethodInfo, err error) {
	switch {
	case t == nil:
		return true, loginv2.LoginResult_LOGIN_RESULT_INVALID, nil, nil
	case len(t.consumedBy) > 0:
		if !bytes.Equal(t.consumedBy, account) {
			return true, loginv2.LoginResult_LOGIN_RESULT_INVALID, nil, nil
		}
		if t.consumedResult == loginv2.LoginResult_LOGIN_RESULT_OK {
			return true, t.consumedResult, t.consumedMethod, nil
		}
		return true, t.consumedResult, nil, nil
	case t.expiry <= s.nowMillis():
		_, err := tx.ExecContext(ctx, s.q(`DELETE FROM login_bind_tickets WHERE ticket_hash = ?`), t.hash)
		return true, loginv2.LoginResult_LOGIN_RESULT_EXPIRED, nil, err
	}
	return false, 0, nil, nil
}

// consume records the ticket's outcome (OK and ALREADY_BOUND only).
func (s *service) consume(ctx context.Context, tx host.Tx, t *ticketRow, account []byte, result loginv2.LoginResult, method *loginv2.MethodInfo) error {
	var cm []byte
	if method != nil {
		var err error
		if cm, err = proto.Marshal(method); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, s.q(`UPDATE login_bind_tickets SET consumed_by_account_id = ?, consumed_result = ?, consumed_at_millis = ?, consumed_method = ? WHERE ticket_hash = ?`),
		account, int64(result), s.nowMillis(), cm, t.hash)
	return err
}

// insertMethod inserts the ticket's method for account. ok is false when (kind, subject) is
// already bound: the unique constraint, not a prior read, decides.
func (s *service) insertMethod(ctx context.Context, tx host.Tx, t *ticketRow, account []byte) (*methodRow, bool, error) {
	pk, err := marshalPasskey(t.passkey)
	if err != nil {
		return nil, false, err
	}
	now := s.nowMillis()
	res, err := tx.ExecContext(ctx, s.q(`INSERT INTO login_methods(`+methodCols+`) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(kind, subject) DO NOTHING`),
		t.methodID, account, int64(t.kind), t.subject, t.keyVersion, t.label, now, now, pk)
	if err != nil {
		return nil, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, false, err
	}
	if n != 1 {
		return nil, false, nil
	}
	return &methodRow{id: t.methodID, account: account, subject: t.subject, keyVersion: t.keyVersion, kind: t.kind, label: t.label, created: now, lastUsed: now, passkey: t.passkey}, true, nil
}
