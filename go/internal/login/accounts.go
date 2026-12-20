package login

import (
	"bytes"
	"context"
	"errors"
	"sort"

	commonv1 "github.com/latenighthack/social/go/gen/common/v1"
	loginv2 "github.com/latenighthack/social/go/gen/login/v2"
	"github.com/latenighthack/social/go/internal/host"
)

// placeMethod binds the ticket's method to account. The (kind, subject) unique constraint
// decides conflicts:
//   - bound to this account: OK with the existing method (same is true);
//   - a PHONE number bound to another account: the number moves here (reassignment, §5.4.1): the
//     old account's phone method is deleted under its account lock and this one is inserted, in
//     this transaction, so the number is never bound twice or to nobody. Of several concurrent
//     redemptions the last to commit holds the number; none of them is refused;
//   - anything else bound to another account: ALREADY_BOUND.
//
// Callers have already taken lockBinding's locks, so the holder cannot change underneath this
// except by its own account removing the method; the loop absorbs that.
func (s *service) placeMethod(ctx context.Context, tx host.Tx, t *ticketRow, account []byte) (m *methodRow, result loginv2.LoginResult, same bool, err error) {
	const bound = loginv2.LoginResult_LOGIN_RESULT_ALREADY_BOUND
	for range 3 {
		m, ok, err := s.insertMethod(ctx, tx, t, account)
		if err != nil || ok {
			return m, loginv2.LoginResult_LOGIN_RESULT_OK, false, err
		}
		existing, err := s.methodBySubject(ctx, tx, t.kind, t.subject, true)
		if err != nil {
			return nil, 0, false, err
		}
		if existing == nil {
			continue // released since the insert conflicted: try again
		}
		if bytes.Equal(existing.account, account) {
			return existing, loginv2.LoginResult_LOGIN_RESULT_OK, true, nil
		}
		if t.kind != loginv2.MethodKind_METHOD_KIND_PHONE {
			return nil, bound, false, nil
		}
		if _, err := s.account(ctx, tx, existing.account, true); err != nil {
			return nil, 0, false, err
		}
		if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM login_methods WHERE method_id = ?`), existing.id); err != nil {
			return nil, 0, false, err
		}
		if m, ok, err = s.insertMethod(ctx, tx, t, account); err != nil {
			return nil, 0, false, err
		} else if ok {
			afterCommit(tx, func() { s.log.Info("login: phone number reassigned to another account") })
			return m, loginv2.LoginResult_LOGIN_RESULT_OK, false, nil
		}
	}
	return nil, bound, false, nil
}

// lockBinding takes, before anything else of the account is read or written, every lock a
// binding change needs, in the one global order (docs/go/login-v2.md §6):
//
//  1. the ticket row (by the caller),
//  2. the identifier: a transaction-scoped advisory lock keyed by the subject HMAC on PostgreSQL
//     (it exists even when no row does yet, so it also orders first-time inserts),
//  3. account rows in ascending account-id order.
//
// Only a phone number can touch two accounts, so only phone tickets lock more than the caller's
// own account. SQLite's single writer needs none of it.
func (s *service) lockBinding(ctx context.Context, tx host.Tx, t *ticketRow, own []byte) error {
	if t.kind != loginv2.MethodKind_METHOD_KIND_PHONE {
		return nil
	}
	if s.deps.Dialect == host.Postgres {
		var key int32
		for _, b := range t.subject[:4] {
			key = key<<8 | int32(b)
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, $2)`, advisoryClass, key); err != nil {
			return err
		}
	}
	holder, err := s.methodBySubject(ctx, tx, t.kind, t.subject, false)
	if err != nil {
		return err
	}
	ids := [][]byte{own}
	if holder != nil && !bytes.Equal(holder.account, own) {
		ids = append(ids, holder.account)
	}
	sort.Slice(ids, func(i, j int) bool { return bytes.Compare(ids[i], ids[j]) < 0 })
	for _, id := range ids {
		if _, err := s.account(ctx, tx, id, true); err != nil {
			return err
		}
	}
	return nil
}

// advisoryClass namespaces login's PostgreSQL advisory locks.
const advisoryClass int32 = 0x4c4f4749

// ---- CreateAccount (§5.6) ----------------------------------------------------------------------

func (s *service) createAccount(ctx context.Context, req *loginv2.CreateAccountRequest) (*loginv2.CreateAccountResponse, error) {
	auth, r := s.verifyAuthorization(req.GetAuthorization(), opCreateAccount, req.GetBindTicket())
	if r != loginv2.LoginResult_LOGIN_RESULT_OK {
		return &loginv2.CreateAccountResponse{Result: r}, nil
	}
	op := auth.GetCreateAccount()
	account := auth.GetAccountId()
	var resp *loginv2.CreateAccountResponse
	err := s.inTx(ctx, func(tx host.Tx) error {
		resp = nil
		ok, err := s.allow(ctx, tx, accountBucket(account), s.cfg.AccountBudgetPerMinute)
		if err != nil {
			return err
		}
		if !ok {
			resp = &loginv2.CreateAccountResponse{Result: loginv2.LoginResult_LOGIN_RESULT_RATE_LIMITED}
			return nil
		}
		t, err := s.lockTicket(ctx, tx, sha(req.GetBindTicket()))
		if err != nil {
			return err
		}
		if done, r, m, err := s.gate(ctx, tx, t, account); done || err != nil {
			resp = &loginv2.CreateAccountResponse{Result: r, Method: m}
			return err
		}
		if t.keyVersion != s.keyVersion() {
			// Issued under a rotated-out identifier key; the client proves the method again.
			resp = &loginv2.CreateAccountResponse{Result: loginv2.LoginResult_LOGIN_RESULT_EXPIRED}
			return nil
		}
		if err := s.lockBinding(ctx, tx, t, account); err != nil {
			return err
		}
		existing, err := s.account(ctx, tx, account, true)
		if err != nil {
			return err
		}
		if existing != nil {
			resp = &loginv2.CreateAccountResponse{Result: loginv2.LoginResult_LOGIN_RESULT_ACCOUNT_EXISTS}
			return nil
		}
		k := op.GetKeyring()
		prfOK := pendingPRF(t)
		if !validKeyring(k) || k.GetRevision() != 1 || k.GetRootGeneration() != 1 ||
			len(op.GetWrappers()) > maxWrappers || !validWrappers(op.GetWrappers(), 1, prfOK) {
			resp = &loginv2.CreateAccountResponse{Result: loginv2.LoginResult_LOGIN_RESULT_INVALID}
			return nil
		}
		now := s.nowMillis()
		res, err := tx.ExecContext(ctx, s.q(`INSERT INTO login_accounts(account_id, created_at_millis, updated_at_millis, keyring_revision, keyring_root_generation, keyring_format_version, keyring_ciphertext) VALUES(?, ?, ?, ?, ?, ?, ?) ON CONFLICT(account_id) DO NOTHING`),
			account, now, now, k.GetRevision(), int64(k.GetRootGeneration()), int64(k.GetFormatVersion()), k.GetCiphertext())
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			resp = &loginv2.CreateAccountResponse{Result: loginv2.LoginResult_LOGIN_RESULT_ACCOUNT_EXISTS}
			return err
		}
		m, r, _, err := s.placeMethod(ctx, tx, t, account)
		if err != nil {
			return err
		}
		if r != loginv2.LoginResult_LOGIN_RESULT_OK {
			// Undo the account insert but keep the recorded outcome.
			if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM login_accounts WHERE account_id = ?`), account); err != nil {
				return err
			}
			resp = &loginv2.CreateAccountResponse{Result: r}
			return s.consume(ctx, tx, t, account, r, nil)
		}
		if err := s.upsertWrappers(ctx, tx, account, op.GetWrappers()); err != nil {
			return err
		}
		info, err := s.methodInfo(ctx, tx, m, 1)
		if err != nil {
			return err
		}
		resp = &loginv2.CreateAccountResponse{Result: loginv2.LoginResult_LOGIN_RESULT_OK, Method: info}
		return s.consume(ctx, tx, t, account, resp.Result, info)
	})
	return resp, err
}

// ---- Bind (§5.7) -------------------------------------------------------------------------------

func (s *service) bind(ctx context.Context, req *loginv2.BindRequest) (*loginv2.BindResponse, error) {
	auth, r := s.verifyAuthorization(req.GetAuthorization(), opBind, req.GetBindTicket())
	if r != loginv2.LoginResult_LOGIN_RESULT_OK {
		return &loginv2.BindResponse{Result: r}, nil
	}
	op := auth.GetBind()
	account := auth.GetAccountId()
	var resp *loginv2.BindResponse
	err := s.inTx(ctx, func(tx host.Tx) error {
		resp = nil
		result := func(r loginv2.LoginResult) error { resp = &loginv2.BindResponse{Result: r}; return nil }
		ok, err := s.allow(ctx, tx, accountBucket(account), s.cfg.AccountBudgetPerMinute)
		if err != nil {
			return err
		}
		if !ok {
			return result(loginv2.LoginResult_LOGIN_RESULT_RATE_LIMITED)
		}
		t, err := s.lockTicket(ctx, tx, sha(req.GetBindTicket()))
		if err != nil {
			return err
		}
		if done, r, m, err := s.gate(ctx, tx, t, account); done || err != nil {
			resp = &loginv2.BindResponse{Result: r, Method: m}
			return err
		}
		if t.keyVersion != s.keyVersion() {
			return result(loginv2.LoginResult_LOGIN_RESULT_EXPIRED)
		}
		if err := s.lockBinding(ctx, tx, t, account); err != nil {
			return err
		}
		acct, err := s.account(ctx, tx, account, true)
		if err != nil {
			return err
		}
		if acct == nil {
			return result(loginv2.LoginResult_LOGIN_RESULT_UNKNOWN_ACCOUNT)
		}
		n, err := s.countInt(ctx, tx, `SELECT COUNT(*) FROM login_methods WHERE account_id = ?`, account)
		if err != nil {
			return err
		}
		if n >= maxMethods {
			return result(loginv2.LoginResult_LOGIN_RESULT_LIMIT_EXCEEDED)
		}
		ws := op.GetWrappers()
		if len(ws) > 0 {
			if op.GetExpectedRevision() != acct.keyring.GetRevision() {
				return result(loginv2.LoginResult_LOGIN_RESULT_REVISION_CONFLICT)
			}
			prfOK := pendingPRF(t)
			if len(ws) > maxWrappers || !validWrappers(ws, acct.keyring.GetRootGeneration(), prfOK) {
				return result(loginv2.LoginResult_LOGIN_RESULT_INVALID)
			}
			changes, err := s.kindChanges(ctx, tx, account, ws)
			if err != nil {
				return err
			}
			if changes {
				return result(loginv2.LoginResult_LOGIN_RESULT_INVALID)
			}
			if total, err := s.wrapperCountAfter(ctx, tx, account, ws); err != nil {
				return err
			} else if total > maxWrappers {
				return result(loginv2.LoginResult_LOGIN_RESULT_LIMIT_EXCEEDED)
			}
		}
		m, r, same, err := s.placeMethod(ctx, tx, t, account)
		if err != nil {
			return err
		}
		if r != loginv2.LoginResult_LOGIN_RESULT_OK {
			resp = &loginv2.BindResponse{Result: r}
			return s.consume(ctx, tx, t, account, r, nil)
		}
		if !same {
			if err := s.upsertWrappers(ctx, tx, account, ws); err != nil {
				return err
			}
		}
		info, err := s.methodInfo(ctx, tx, m, acct.keyring.GetRootGeneration())
		if err != nil {
			return err
		}
		resp = &loginv2.BindResponse{Result: loginv2.LoginResult_LOGIN_RESULT_OK, Method: info}
		return s.consume(ctx, tx, t, account, resp.Result, info)
	})
	return resp, err
}

// pendingPRF allows, in CreateAccount and Bind, only a PRF wrapper for the ticket's pending passkey.
func pendingPRF(t *ticketRow) func(loginv2.UnlockKind, []byte) bool {
	return func(kind loginv2.UnlockKind, id []byte) bool {
		return kind == loginv2.UnlockKind_UNLOCK_KIND_PASSKEY_PRF && t.kind == loginv2.MethodKind_METHOD_KIND_PASSKEY && bytes.Equal(id, t.methodID)
	}
}

// wrapperCountAfter is the account's wrapper count once ws are upserted.
func (s *service) wrapperCountAfter(ctx context.Context, tx host.Tx, account []byte, ws []*loginv2.RootWrapper) (int, error) {
	n, err := s.countInt(ctx, tx, `SELECT COUNT(*) FROM login_wrappers WHERE account_id = ?`, account)
	if err != nil {
		return 0, err
	}
	for _, w := range ws {
		exists, err := s.countInt(ctx, tx, `SELECT COUNT(*) FROM login_wrappers WHERE account_id = ? AND unlock_id = ?`, account, w.GetUnlockId())
		if err != nil {
			return 0, err
		}
		if exists == 0 {
			n++
		}
	}
	return n, nil
}

// ---- signed management RPCs --------------------------------------------------------------------

// managed runs §3.1 for a nonce-authorized RPC: verify, consume the nonce in its own committed
// transaction, then run fn in a second transaction with the account locked (UNKNOWN_ACCOUNT when
// it does not exist).
func (s *service) managed(ctx context.Context, sc *commonv1.SignedContent, op opKind, fn func(tx host.Tx, auth *loginv2.AccountAuthorization, acct *accountRow) error) (loginv2.LoginResult, error) {
	auth, r := s.verifyAuthorization(sc, op, nil)
	if r != loginv2.LoginResult_LOGIN_RESULT_OK {
		return r, nil
	}
	r, err := s.consumeAccountProof(ctx, auth)
	if err != nil || r != loginv2.LoginResult_LOGIN_RESULT_OK {
		return r, err
	}
	err = s.inTx(ctx, func(tx host.Tx) error {
		r = loginv2.LoginResult_LOGIN_RESULT_OK
		acct, err := s.account(ctx, tx, auth.GetAccountId(), true)
		if err != nil {
			return err
		}
		if acct == nil {
			r = loginv2.LoginResult_LOGIN_RESULT_UNKNOWN_ACCOUNT
			return nil
		}
		return fn(tx, auth, acct)
	})
	var rb rollback
	if errors.As(err, &rb) {
		return rb.result, nil
	}
	return r, err
}

func (s *service) listMethods(ctx context.Context, req *loginv2.ListMethodsRequest) (*loginv2.ListMethodsResponse, error) {
	resp := &loginv2.ListMethodsResponse{}
	r, err := s.managed(ctx, req.GetAuthorization(), opListMethods, func(tx host.Tx, _ *loginv2.AccountAuthorization, acct *accountRow) error {
		gen := acct.keyring.GetRootGeneration()
		ws, err := s.wrappers(ctx, tx, acct.id, gen)
		if err != nil {
			return err
		}
		unlock := map[string]bool{}
		resp = &loginv2.ListMethodsResponse{KeyringRevision: acct.keyring.GetRevision()}
		for _, w := range ws {
			switch w.GetKind() {
			case loginv2.UnlockKind_UNLOCK_KIND_PLATFORM_SECRET:
				resp.PlatformSecretWrappers++
			case loginv2.UnlockKind_UNLOCK_KIND_PASSKEY_PRF:
				resp.PasskeyPrfWrappers++
				unlock[string(w.GetUnlockId())] = true
			case loginv2.UnlockKind_UNLOCK_KIND_RECOVERY_CODE:
				resp.RecoveryCodeWrappers++
			}
		}
		ms, err := s.methodsOf(ctx, tx, acct.id)
		if err != nil {
			return err
		}
		for _, m := range ms {
			resp.Methods = append(resp.Methods, m.info(unlock[string(m.id)]))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if r != loginv2.LoginResult_LOGIN_RESULT_OK {
		resp = &loginv2.ListMethodsResponse{}
	}
	resp.Result = r
	return resp, nil
}

func (s *service) removeMethod(ctx context.Context, req *loginv2.RemoveMethodRequest) (*loginv2.RemoveMethodResponse, error) {
	r, err := s.managed(ctx, req.GetAuthorization(), opRemoveMethod, func(tx host.Tx, auth *loginv2.AccountAuthorization, acct *accountRow) error {
		id := auth.GetRemoveMethod().GetMethodId()
		m, err := s.methodByID(ctx, tx, id)
		if err != nil {
			return err
		}
		if m == nil || !bytes.Equal(m.account, acct.id) {
			return rollback{loginv2.LoginResult_LOGIN_RESULT_NOT_FOUND}
		}
		n, err := s.countInt(ctx, tx, `SELECT COUNT(*) FROM login_methods WHERE account_id = ?`, acct.id)
		if err != nil {
			return err
		}
		if n <= 1 {
			return rollback{loginv2.LoginResult_LOGIN_RESULT_LAST_METHOD}
		}
		if ownsWrapper(m.kind) {
			gen := acct.keyring.GetRootGeneration()
			own, err := s.countInt(ctx, tx, `SELECT COUNT(*) FROM login_wrappers WHERE account_id = ? AND unlock_id = ? AND root_generation = ?`, acct.id, m.id, gen)
			if err != nil {
				return err
			}
			all, err := s.countInt(ctx, tx, `SELECT COUNT(*) FROM login_wrappers WHERE account_id = ? AND root_generation = ?`, acct.id, gen)
			if err != nil {
				return err
			}
			if own > 0 && all == own {
				return rollback{loginv2.LoginResult_LOGIN_RESULT_LAST_UNLOCK_ROUTE}
			}
			if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM login_wrappers WHERE account_id = ? AND unlock_id = ?`), acct.id, m.id); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, s.q(`DELETE FROM login_methods WHERE method_id = ?`), m.id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &loginv2.RemoveMethodResponse{Result: r}, nil
}

func (s *service) putWrappedKeyring(ctx context.Context, req *loginv2.PutWrappedKeyringRequest) (*loginv2.PutWrappedKeyringResponse, error) {
	resp := &loginv2.PutWrappedKeyringResponse{}
	r, err := s.managed(ctx, req.GetAuthorization(), opPutWrappedKeyring, func(tx host.Tx, auth *loginv2.AccountAuthorization, acct *accountRow) error {
		op := auth.GetPutWrappedKeyring()
		cur := acct.keyring
		resp.Revision = cur.GetRevision()
		if op.GetExpectedRevision() != cur.GetRevision() {
			return rollback{loginv2.LoginResult_LOGIN_RESULT_REVISION_CONFLICT}
		}
		k, puts, dels := op.GetKeyring(), op.GetPutWrappers(), op.GetDeleteUnlockIds()
		if k == nil && len(puts) == 0 && len(dels) == 0 {
			return rollback{loginv2.LoginResult_LOGIN_RESULT_INVALID}
		}
		if len(puts) > maxWrappers || len(dels) > 2*maxWrappers {
			return rollback{loginv2.LoginResult_LOGIN_RESULT_INVALID}
		}
		gen, rotation := cur.GetRootGeneration(), false
		if k != nil {
			if !validKeyring(k) || k.GetRevision() != cur.GetRevision()+1 ||
				(k.GetRootGeneration() != cur.GetRootGeneration() && k.GetRootGeneration() != cur.GetRootGeneration()+1) {
				return rollback{loginv2.LoginResult_LOGIN_RESULT_INVALID}
			}
			rotation, gen = k.GetRootGeneration() != cur.GetRootGeneration(), k.GetRootGeneration()
		}
		ms, err := s.methodsOf(ctx, tx, acct.id)
		if err != nil {
			return err
		}
		owners := map[string]loginv2.MethodKind{}
		for _, m := range ms {
			owners[string(m.id)] = m.kind
		}
		owned := func(kind loginv2.UnlockKind, id []byte) bool {
			switch owners[string(id)] {
			case loginv2.MethodKind_METHOD_KIND_PASSKEY:
				return kind == loginv2.UnlockKind_UNLOCK_KIND_PASSKEY_PRF
			case loginv2.MethodKind_METHOD_KIND_RECOVERY_CODE:
				return kind == loginv2.UnlockKind_UNLOCK_KIND_RECOVERY_CODE
			}
			return false
		}
		if !validWrappers(puts, gen, owned) {
			return rollback{loginv2.LoginResult_LOGIN_RESULT_INVALID}
		}
		if !rotation {
			changes, err := s.kindChanges(ctx, tx, acct.id, puts)
			if err != nil {
				return err
			}
			if changes {
				return rollback{loginv2.LoginResult_LOGIN_RESULT_INVALID}
			}
		}
		before, err := s.countInt(ctx, tx, `SELECT COUNT(*) FROM login_wrappers WHERE account_id = ? AND root_generation = ?`, acct.id, cur.GetRootGeneration())
		if err != nil {
			return err
		}
		if rotation {
			if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM login_wrappers WHERE account_id = ?`), acct.id); err != nil {
				return err
			}
		} else {
			for _, id := range dels {
				if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM login_wrappers WHERE account_id = ? AND unlock_id = ?`), acct.id, id); err != nil {
					return err
				}
			}
		}
		if err := s.upsertWrappers(ctx, tx, acct.id, puts); err != nil {
			return err
		}
		after, err := s.countInt(ctx, tx, `SELECT COUNT(*) FROM login_wrappers WHERE account_id = ? AND root_generation = ?`, acct.id, gen)
		if err != nil {
			return err
		}
		total, err := s.countInt(ctx, tx, `SELECT COUNT(*) FROM login_wrappers WHERE account_id = ?`, acct.id)
		if err != nil {
			return err
		}
		if total > maxWrappers {
			return rollback{loginv2.LoginResult_LOGIN_RESULT_LIMIT_EXCEEDED}
		}
		if before > 0 && after == 0 {
			return rollback{loginv2.LoginResult_LOGIN_RESULT_LAST_UNLOCK_ROUTE}
		}
		if k != nil {
			res, err := tx.ExecContext(ctx, s.q(`UPDATE login_accounts SET keyring_revision = ?, keyring_root_generation = ?, keyring_format_version = ?, keyring_ciphertext = ?, updated_at_millis = ? WHERE account_id = ? AND keyring_revision = ?`),
				k.GetRevision(), int64(k.GetRootGeneration()), int64(k.GetFormatVersion()), k.GetCiphertext(), s.nowMillis(), acct.id, cur.GetRevision())
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				if err != nil {
					return err
				}
				return rollback{loginv2.LoginResult_LOGIN_RESULT_REVISION_CONFLICT}
			}
			resp.Revision = k.GetRevision()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	resp.Result = r
	return resp, nil
}

func (s *service) getWrappedKeyring(ctx context.Context, req *loginv2.GetWrappedKeyringRequest) (*loginv2.GetWrappedKeyringResponse, error) {
	resp := &loginv2.GetWrappedKeyringResponse{}
	r, err := s.managed(ctx, req.GetAuthorization(), opGetWrappedKeyring, func(tx host.Tx, _ *loginv2.AccountAuthorization, acct *accountRow) error {
		wk, err := s.wrappedKeyring(ctx, tx, acct)
		resp.Keyring = wk
		return err
	})
	if err != nil {
		return nil, err
	}
	if r != loginv2.LoginResult_LOGIN_RESULT_OK {
		resp.Keyring = nil
	}
	resp.Result = r
	return resp, nil
}
