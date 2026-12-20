package login

import (
	"context"

	loginv2 "github.com/latenighthack/social/go/gen/login/v2"
	"github.com/latenighthack/social/go/internal/host"
)

// The recovery code (docs/go/login-v2.md §5.12). The client generates the code and derives from it
// a lookup id (sent here) and a KEK (never sent); HKDF keeps the two independent, so nothing the
// server holds or sees unwraps the recovery wrapper. The lookup id is a METHOD_KIND_RECOVERY_CODE
// subject, stored only as its keyed HMAC like every other identifier, and the wrapper's unlock id
// is the method id, so the code is a login method and an unlock route at once, like a passkey.

const (
	kRecoveryCode = loginv2.MethodKind_METHOD_KIND_RECOVERY_CODE
	uRecoveryCode = loginv2.UnlockKind_UNLOCK_KIND_RECOVERY_CODE
)

// ---- SetRecoveryCode ---------------------------------------------------------------------------

// setRecoveryCode creates the account's recovery code or replaces it. Replacing deletes the old
// code's method and wrapper in the same transaction (under the account lock), so the old code
// stops working exactly when the new one starts.
func (s *service) setRecoveryCode(ctx context.Context, req *loginv2.SetRecoveryCodeRequest) (*loginv2.SetRecoveryCodeResponse, error) {
	resp := &loginv2.SetRecoveryCodeResponse{}
	r, err := s.managed(ctx, req.GetAuthorization(), opSetRecoveryCode, func(tx host.Tx, auth *loginv2.AccountAuthorization, acct *accountRow) error {
		op := auth.GetSetRecoveryCode()
		w := op.GetWrapper()
		recoveryOnly := func(kind loginv2.UnlockKind, _ []byte) bool { return kind == uRecoveryCode }
		if len(op.GetLookupId()) != lookupIDSize || w.GetKind() != uRecoveryCode ||
			!validWrappers([]*loginv2.RootWrapper{w}, acct.keyring.GetRootGeneration(), recoveryOnly) {
			return rollback{loginv2.LoginResult_LOGIN_RESULT_INVALID}
		}
		if op.GetExpectedRevision() != acct.keyring.GetRevision() {
			return rollback{loginv2.LoginResult_LOGIN_RESULT_REVISION_CONFLICT}
		}
		if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM login_wrappers WHERE account_id = ? AND unlock_id IN (SELECT method_id FROM login_methods WHERE account_id = ? AND kind = ?)`),
			acct.id, acct.id, int64(kRecoveryCode)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM login_methods WHERE account_id = ? AND kind = ?`), acct.id, int64(kRecoveryCode)); err != nil {
			return err
		}
		ws := []*loginv2.RootWrapper{w}
		if changes, err := s.kindChanges(ctx, tx, acct.id, ws); err != nil {
			return err
		} else if changes {
			return rollback{loginv2.LoginResult_LOGIN_RESULT_INVALID}
		}
		n, err := s.countInt(ctx, tx, `SELECT COUNT(*) FROM login_methods WHERE account_id = ?`, acct.id)
		if err != nil {
			return err
		}
		if n >= maxMethods {
			return rollback{loginv2.LoginResult_LOGIN_RESULT_LIMIT_EXCEEDED}
		}
		if total, err := s.wrapperCountAfter(ctx, tx, acct.id, ws); err != nil {
			return err
		} else if total > maxWrappers {
			return rollback{loginv2.LoginResult_LOGIN_RESULT_LIMIT_EXCEEDED}
		}
		// Any unique violation (the method id is taken, or another account holds this lookup id)
		// refuses the code; the client generates a new one. The database, not a prior read, decides.
		now := s.nowMillis()
		res, err := tx.ExecContext(ctx, s.q(`INSERT INTO login_methods(`+methodCols+`) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`),
			w.GetUnlockId(), acct.id, int64(kRecoveryCode), s.subject(kRecoveryCode, op.GetLookupId()), s.keyVersion(), recoveryLabel, now, now, nil)
		if err != nil {
			return err
		}
		if inserted, err := res.RowsAffected(); err != nil {
			return err
		} else if inserted != 1 {
			return rollback{loginv2.LoginResult_LOGIN_RESULT_INVALID}
		}
		if err := s.upsertWrappers(ctx, tx, acct.id, ws); err != nil {
			return err
		}
		resp.Method = (&methodRow{id: w.GetUnlockId(), account: acct.id, kind: kRecoveryCode, label: recoveryLabel, created: now, lastUsed: now}).info(false)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if r != loginv2.LoginResult_LOGIN_RESULT_OK {
		resp.Method = nil
	}
	resp.Result = r
	return resp, nil
}

// ---- RecoverWithCode ---------------------------------------------------------------------------

// recoverWithCode answers a lookup id with the bound account's ciphertext, or INVALID. A malformed,
// unknown or replaced lookup id all get the same INVALID, and the per-lookup-id attempt is counted
// before the lookup whether or not it is bound, so RATE_LIMITED reveals nothing either.
func (s *service) recoverWithCode(ctx context.Context, req *loginv2.RecoverWithCodeRequest) (*loginv2.AuthenticateResponse, error) {
	id := req.GetLookupId()
	if len(id) != lookupIDSize {
		return authResult(loginv2.LoginResult_LOGIN_RESULT_INVALID), nil
	}
	var resp *loginv2.AuthenticateResponse
	err := s.inTx(ctx, func(tx host.Tx) error {
		resp = nil
		for _, b := range []struct {
			bucket []byte
			limit  int
		}{{globalBucket, s.cfg.GlobalBudgetPerMinute}, {recoveryBucket(s.subject(kRecoveryCode, id)), recoveryAttempts}} {
			ok, err := s.allow(ctx, tx, b.bucket, b.limit)
			if err != nil {
				return err
			}
			if !ok {
				resp = authResult(loginv2.LoginResult_LOGIN_RESULT_RATE_LIMITED)
				return nil
			}
		}
		m, err := s.findMethod(ctx, tx, kRecoveryCode, id)
		if err != nil {
			return err
		}
		if m == nil {
			resp = authResult(loginv2.LoginResult_LOGIN_RESULT_INVALID)
			return nil
		}
		resp, err = s.boundLogin(ctx, tx, m)
		return err
	})
	return resp, err
}
