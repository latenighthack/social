package login

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"

	commonv1 "github.com/latenighthack/social/go/gen/common/v1"
	loginv2 "github.com/latenighthack/social/go/gen/login/v2"
	"github.com/latenighthack/social/go/internal/host"
	"github.com/latenighthack/social/go/internal/signing"
	"google.golang.org/protobuf/proto"
)

type opKind int

const (
	opCreateAccount opKind = iota
	opBind
	opListMethods
	opRemoveMethod
	opPutWrappedKeyring
	opGetWrappedKeyring
	opSetRecoveryCode
)

func (k opKind) matches(a *loginv2.AccountAuthorization) bool {
	switch k {
	case opCreateAccount:
		return a.GetCreateAccount() != nil
	case opBind:
		return a.GetBind() != nil
	case opListMethods:
		return a.GetListMethods() != nil
	case opRemoveMethod:
		return a.GetRemoveMethod() != nil
	case opPutWrappedKeyring:
		return a.GetPutWrappedKeyring() != nil
	case opGetWrappedKeyring:
		return a.GetGetWrappedKeyring() != nil
	case opSetRecoveryCode:
		return a.GetSetRecoveryCode() != nil
	}
	return false
}

// verifyAuthorization runs docs/go/login-v2.md §3.1 steps 1 to 5 and the ticket half of step 6.
// It touches no state. For CreateAccount and Bind, ticket is the raw bind ticket.
func (s *service) verifyAuthorization(sc *commonv1.SignedContent, op opKind, ticket []byte) (*loginv2.AccountAuthorization, loginv2.LoginResult) {
	const invalid, unauthorized = loginv2.LoginResult_LOGIN_RESULT_INVALID, loginv2.LoginResult_LOGIN_RESULT_UNAUTHORIZED
	// 1. Shape.
	if sc == nil || len(sc.GetContent()) > maxAuthorization || len(sc.GetSignatures()) != 1 {
		return nil, invalid
	}
	sig := sc.GetSignatures()[0]
	if len(sig.GetSignerKeyHash()) != signing.KeyHashLength || len(sig.GetSignature()) != signing.SignatureLength {
		return nil, invalid
	}
	// 2. Parse; the operation must match the RPC.
	auth := &loginv2.AccountAuthorization{}
	if err := proto.Unmarshal(sc.GetContent(), auth); err != nil || !op.matches(auth) {
		return nil, invalid
	}
	// 3. Audience.
	if auth.GetAudience() != s.cfg.Audience {
		return nil, invalid
	}
	// 4. Account key.
	key, err := signing.DecodePublicKey(auth.GetAccountId())
	if err != nil {
		return nil, invalid
	}
	// 5. Signature (label 7; high-S accepted). Verify checks the key-hash hint too.
	if !signing.Verify(sc, signing.LabelAccountAuthorization, key) {
		return nil, unauthorized
	}
	// 6. Freshness, ticket half. The nonce half needs the database (consumeAccountProof).
	switch op {
	case opCreateAccount, opBind:
		if auth.GetChallenge() != "" || len(ticket) == 0 || len(ticket) > maxTicket || !bytes.Equal(sha(ticket), auth.GetBindTicketHash()) {
			return nil, invalid
		}
	default:
		if len(auth.GetBindTicketHash()) != 0 || auth.GetChallenge() == "" || len(auth.GetChallenge()) > maxOIDCNonce {
			return nil, invalid
		}
	}
	return auth, loginv2.LoginResult_LOGIN_RESULT_OK
}

// consumeAccountProof consumes the ACCOUNT_PROOF nonce in its own committed transaction (§3.1
// step 6), after charging the account's request budget. A rate-limited request leaves the nonce
// unspent.
func (s *service) consumeAccountProof(ctx context.Context, auth *loginv2.AccountAuthorization) (loginv2.LoginResult, error) {
	var result loginv2.LoginResult
	err := s.inTx(ctx, func(tx host.Tx) error {
		ok, err := s.allow(ctx, tx, accountBucket(auth.GetAccountId()), s.cfg.AccountBudgetPerMinute)
		if err != nil {
			return err
		}
		if !ok {
			result = loginv2.LoginResult_LOGIN_RESULT_RATE_LIMITED
			return nil
		}
		result, err = s.consumeNonce(ctx, tx, auth.GetChallenge(), loginv2.NoncePurpose_NONCE_PURPOSE_ACCOUNT_PROOF)
		return err
	})
	return result, err
}

// consumeNonce deletes the nonce row and reports OK, INVALID (unknown, already used or wrong
// purpose) or EXPIRED. Deleting with a row count makes concurrent consumers race on the delete,
// so exactly one wins. A wrong-purpose or expired nonce is burnt as well.
func (s *service) consumeNonce(ctx context.Context, tx host.Tx, nonce string, purpose loginv2.NoncePurpose) (loginv2.LoginResult, error) {
	raw, err := base64.RawURLEncoding.DecodeString(nonce)
	if err != nil || len(raw) != 32 {
		return loginv2.LoginResult_LOGIN_RESULT_INVALID, nil
	}
	h := sha([]byte(nonce))
	var p, expiry int64
	err = tx.QueryRowContext(ctx, s.q(`SELECT purpose, expiry_millis FROM login_nonces WHERE nonce_hash = ?`+s.forUpdate()), h).Scan(&p, &expiry)
	if errors.Is(err, sql.ErrNoRows) {
		return loginv2.LoginResult_LOGIN_RESULT_INVALID, nil
	}
	if err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, s.q(`DELETE FROM login_nonces WHERE nonce_hash = ?`), h)
	if err != nil {
		return 0, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return loginv2.LoginResult_LOGIN_RESULT_INVALID, err
	}
	switch {
	case expiry <= s.nowMillis():
		return loginv2.LoginResult_LOGIN_RESULT_EXPIRED, nil
	case loginv2.NoncePurpose(p) != purpose:
		return loginv2.LoginResult_LOGIN_RESULT_INVALID, nil
	}
	return loginv2.LoginResult_LOGIN_RESULT_OK, nil
}
