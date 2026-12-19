package login

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"strings"
	"unicode/utf8"

	loginv2 "github.com/latenighthack/social/go/gen/login/v2"
	"github.com/latenighthack/social/go/internal/host"
	"github.com/latenighthack/social/go/internal/login/oidc"
	"github.com/latenighthack/social/go/internal/login/passkey"
	"github.com/latenighthack/social/go/internal/login/phone"
	"google.golang.org/protobuf/proto"
)

func authResult(r loginv2.LoginResult) *loginv2.AuthenticateResponse {
	return &loginv2.AuthenticateResponse{Result: r}
}

// ---- §5.2 ticket issuance ----------------------------------------------------------------------

// boundLogin answers a proven, bound method: touch it and return the account's ciphertext.
func (s *service) boundLogin(ctx context.Context, tx host.Tx, m *methodRow) (*loginv2.AuthenticateResponse, error) {
	now := s.nowMillis()
	pk, err := marshalPasskey(m.passkey)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, s.q(`UPDATE login_methods SET last_used_at_millis = ?, passkey = ? WHERE method_id = ?`), now, pk, m.id); err != nil {
		return nil, err
	}
	m.lastUsed = now
	acct, err := s.account(ctx, tx, m.account, false)
	if err != nil {
		return nil, err
	}
	if acct == nil {
		return nil, errors.New("login: method without account")
	}
	wk, err := s.wrappedKeyring(ctx, tx, acct)
	if err != nil {
		return nil, err
	}
	info, err := s.methodInfo(ctx, tx, m, acct.keyring.GetRootGeneration())
	if err != nil {
		return nil, err
	}
	return &loginv2.AuthenticateResponse{Result: loginv2.LoginResult_LOGIN_RESULT_OK, Method: info, Keyring: wk}, nil
}

// issueTicket stores a bind ticket for a proven (kind, id) and returns the raw ticket and the
// pending method.
func (s *service) issueTicket(ctx context.Context, tx host.Tx, kind loginv2.MethodKind, id []byte, label string, pk *loginv2.PasskeyCredentialRecord) ([]byte, *loginv2.MethodInfo, error) {
	ticket, methodID := randomBytes(32), randomBytes(16)
	pkb, err := marshalPasskey(pk)
	if err != nil {
		return nil, nil, err
	}
	now := s.nowMillis()
	expiry := now + ticketTTL.Milliseconds()
	if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO login_bind_tickets(ticket_hash, kind, subject, subject_key_version, method_id, label, passkey, expiry_millis) VALUES(?, ?, ?, ?, ?, ?, ?, ?)`),
		sha(ticket), int64(kind), s.subject(kind, id), s.keyVersion(), methodID, label, pkb, expiry); err != nil {
		return nil, nil, err
	}
	afterCommit(tx, func() { s.scheduleGC(expiry) })
	pending := (&methodRow{id: methodID, kind: kind, label: label, created: now, lastUsed: now, passkey: pk}).info(false)
	return ticket, pending, nil
}

func needsBinding(ticket []byte, pending *loginv2.MethodInfo) *loginv2.AuthenticateResponse {
	return &loginv2.AuthenticateResponse{
		Result:                     loginv2.LoginResult_LOGIN_RESULT_NEEDS_BINDING,
		BindTicket:                 ticket,
		BindTicketExpiresInSeconds: int64(ticketTTL.Seconds()),
		Method:                     pending,
	}
}

// ---- RequestNonce (§5.1) -----------------------------------------------------------------------

func (s *service) requestNonce(ctx context.Context, req *loginv2.RequestNonceRequest) (*loginv2.RequestNonceResponse, error) {
	switch req.GetPurpose() {
	case loginv2.NoncePurpose_NONCE_PURPOSE_OIDC, loginv2.NoncePurpose_NONCE_PURPOSE_ACCOUNT_PROOF:
	default:
		return &loginv2.RequestNonceResponse{Result: loginv2.LoginResult_LOGIN_RESULT_INVALID}, nil
	}
	nonce := base64.RawURLEncoding.EncodeToString(randomBytes(32))
	expiry := s.nowMillis() + nonceTTL.Milliseconds()
	limited := false
	err := s.inTx(ctx, func(tx host.Tx) error {
		ok, err := s.allowGlobal(ctx, tx)
		if limited = !ok; err != nil || limited {
			return err
		}
		_, err = tx.ExecContext(ctx, s.q(`INSERT INTO login_nonces(nonce_hash, purpose, expiry_millis) VALUES(?, ?, ?)`), sha([]byte(nonce)), int64(req.GetPurpose()), expiry)
		return err
	})
	if err != nil {
		return nil, err
	}
	if limited {
		return &loginv2.RequestNonceResponse{Result: loginv2.LoginResult_LOGIN_RESULT_RATE_LIMITED}, nil
	}
	s.scheduleGC(expiry)
	return &loginv2.RequestNonceResponse{Result: loginv2.LoginResult_LOGIN_RESULT_OK, Nonce: nonce, ExpiresInSeconds: int64(nonceTTL.Seconds())}, nil
}

// ---- AuthenticateSocial (§5.3) -----------------------------------------------------------------

func (s *service) authenticateSocial(ctx context.Context, req *loginv2.AuthenticateSocialRequest) (*loginv2.AuthenticateResponse, error) {
	kind := req.GetKind()
	v := s.oidc[kind]
	if (kind != loginv2.MethodKind_METHOD_KIND_APPLE && kind != loginv2.MethodKind_METHOD_KIND_GOOGLE) || v == nil {
		return authResult(loginv2.LoginResult_LOGIN_RESULT_PROVIDER_UNAVAILABLE), nil
	}
	if n := len(req.GetIdToken()); n < 1 || n > maxIDToken {
		return authResult(loginv2.LoginResult_LOGIN_RESULT_INVALID), nil
	}
	if n := len(req.GetNonce()); n < 1 || n > maxOIDCNonce {
		return authResult(loginv2.LoginResult_LOGIN_RESULT_INVALID), nil
	}
	claims, err := v.Verify(ctx, req.GetIdToken())
	if errors.Is(err, oidc.ErrUnavailable) {
		s.log.Warn("login: provider keys unavailable", "kind", kind.String())
		return authResult(loginv2.LoginResult_LOGIN_RESULT_PROVIDER_UNAVAILABLE), nil
	}
	if err != nil {
		return authResult(loginv2.LoginResult_LOGIN_RESULT_UNAUTHORIZED), nil
	}
	want, label := req.GetNonce(), "Google"
	if kind == loginv2.MethodKind_METHOD_KIND_APPLE {
		want, label = oidc.AppleNonce(req.GetNonce()), "Apple"
	}
	if claims.Nonce != want {
		return authResult(loginv2.LoginResult_LOGIN_RESULT_UNAUTHORIZED), nil
	}
	var resp *loginv2.AuthenticateResponse
	err = s.inTx(ctx, func(tx host.Tx) error {
		resp = nil
		ok, err := s.allowGlobal(ctx, tx)
		if err != nil {
			return err
		}
		if !ok {
			resp = authResult(loginv2.LoginResult_LOGIN_RESULT_RATE_LIMITED)
			return nil
		}
		switch r, err := s.consumeNonce(ctx, tx, req.GetNonce(), loginv2.NoncePurpose_NONCE_PURPOSE_OIDC); {
		case err != nil:
			return err
		case r == loginv2.LoginResult_LOGIN_RESULT_EXPIRED:
			resp = authResult(r)
			return nil
		case r != loginv2.LoginResult_LOGIN_RESULT_OK:
			resp = authResult(loginv2.LoginResult_LOGIN_RESULT_UNAUTHORIZED)
			return nil
		}
		id := []byte(claims.Subject)
		m, err := s.findMethod(ctx, tx, kind, id)
		if err != nil {
			return err
		}
		if m != nil {
			resp, err = s.boundLogin(ctx, tx, m)
			return err
		}
		ticket, pending, err := s.issueTicket(ctx, tx, kind, id, label, nil)
		if err != nil {
			return err
		}
		resp = needsBinding(ticket, pending)
		resp.Prefill = &loginv2.ProfilePrefill{DisplayName: claims.Name, PhotoUrl: claims.Picture, Email: claims.Email}
		return nil
	})
	return resp, err
}

// ---- Phone (§5.4) ------------------------------------------------------------------------------

type phoneRow struct {
	codeHash, salt                       []byte
	expiry, attempts, lastSent, winStart int64
	sends                                int64
}

func (s *service) phoneRow(ctx context.Context, tx host.Tx, key []byte) (*phoneRow, error) {
	r := &phoneRow{}
	err := tx.QueryRowContext(ctx, s.q(`SELECT code_hash, salt, expiry_millis, attempts_remaining, last_sent_at_millis, send_window_started_at_millis, sends_in_window FROM login_phone_challenges WHERE phone_hash = ?`+s.forUpdate()), key).
		Scan(&r.codeHash, &r.salt, &r.expiry, &r.attempts, &r.lastSent, &r.winStart, &r.sends)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// clearCode retires the live code but keeps the row's send counters until the window ends.
func (s *service) clearCode(ctx context.Context, tx host.Tx, key []byte) error {
	_, err := tx.ExecContext(ctx, s.q(`UPDATE login_phone_challenges SET code_hash = NULL, salt = NULL, expiry_millis = 0, attempts_remaining = 0 WHERE phone_hash = ?`), key)
	return err
}

func (s *service) startPhoneCode(ctx context.Context, req *loginv2.StartPhoneCodeRequest) (*loginv2.StartPhoneCodeResponse, error) {
	if s.sms == nil {
		return &loginv2.StartPhoneCodeResponse{Result: loginv2.LoginResult_LOGIN_RESULT_PROVIDER_UNAVAILABLE}, nil
	}
	e164, err := phone.Normalize(req.GetPhoneNumber(), req.GetDefaultRegion())
	if err != nil {
		return &loginv2.StartPhoneCodeResponse{Result: loginv2.LoginResult_LOGIN_RESULT_INVALID}, nil
	}
	code, err := phone.NewCode()
	if err != nil {
		return nil, err
	}
	salt := randomBytes(16)
	hash := phone.HashCode(salt, code)
	key := s.subject(loginv2.MethodKind_METHOD_KIND_PHONE, []byte(e164))
	result := loginv2.LoginResult_LOGIN_RESULT_OK
	err = s.inTx(ctx, func(tx host.Tx) error {
		result = loginv2.LoginResult_LOGIN_RESULT_OK
		ok, err := s.allowGlobal(ctx, tx)
		if err != nil {
			return err
		}
		if !ok {
			result = loginv2.LoginResult_LOGIN_RESULT_RATE_LIMITED
			return nil
		}
		now := s.nowMillis()
		winStart, sends := now, int64(0)
		row, err := s.phoneRow(ctx, tx, key)
		if err != nil {
			return err
		}
		if row != nil {
			if now < row.lastSent+phoneCooldown.Milliseconds() {
				result = loginv2.LoginResult_LOGIN_RESULT_RATE_LIMITED
				return nil
			}
			if now < row.winStart+phoneSendWindow.Milliseconds() {
				winStart, sends = row.winStart, row.sends
			}
			if sends >= phoneSendsPerWin {
				result = loginv2.LoginResult_LOGIN_RESULT_RATE_LIMITED
				return nil
			}
		}
		expiry := now + phoneCodeTTL.Milliseconds()
		if _, err := tx.ExecContext(ctx, s.q(`
INSERT INTO login_phone_challenges(phone_hash, code_hash, salt, expiry_millis, attempts_remaining, last_sent_at_millis, send_window_started_at_millis, sends_in_window)
VALUES(?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(phone_hash) DO UPDATE SET code_hash = excluded.code_hash, salt = excluded.salt, expiry_millis = excluded.expiry_millis,
  attempts_remaining = excluded.attempts_remaining, last_sent_at_millis = excluded.last_sent_at_millis,
  send_window_started_at_millis = excluded.send_window_started_at_millis, sends_in_window = excluded.sends_in_window`),
			key, hash, salt, expiry, int64(phoneAttempts), now, winStart, sends+1); err != nil {
			return err
		}
		deadline := max(expiry, winStart+phoneSendWindow.Milliseconds())
		afterCommit(tx, func() { s.scheduleGC(deadline) })
		return nil
	})
	if err != nil {
		return nil, err
	}
	if result != loginv2.LoginResult_LOGIN_RESULT_OK {
		return &loginv2.StartPhoneCodeResponse{Result: result}, nil
	}
	// Send after commit. The plaintext number exists only in memory for this call.
	if err := s.sms.Send(ctx, e164, phone.Message(code)); err != nil {
		s.log.Warn("login: sms send failed", "error_type", errorType(err))
		if err := s.inTx(ctx, func(tx host.Tx) error {
			_, err := tx.ExecContext(ctx, s.q(`UPDATE login_phone_challenges SET code_hash = NULL, salt = NULL, expiry_millis = 0, attempts_remaining = 0 WHERE phone_hash = ? AND code_hash = ?`), key, hash)
			return err
		}); err != nil {
			return nil, err
		}
		return &loginv2.StartPhoneCodeResponse{Result: loginv2.LoginResult_LOGIN_RESULT_PROVIDER_UNAVAILABLE}, nil
	}
	return &loginv2.StartPhoneCodeResponse{Result: loginv2.LoginResult_LOGIN_RESULT_OK, ExpiresInSeconds: int64(phoneCodeTTL.Seconds())}, nil
}

func (s *service) verifyPhoneCode(ctx context.Context, req *loginv2.VerifyPhoneCodeRequest) (*loginv2.AuthenticateResponse, error) {
	if s.sms == nil {
		return authResult(loginv2.LoginResult_LOGIN_RESULT_PROVIDER_UNAVAILABLE), nil
	}
	e164, err := phone.Normalize(req.GetPhoneNumber(), req.GetDefaultRegion())
	if err != nil || len(req.GetCode()) == 0 || len(req.GetCode()) > maxPhoneCode {
		return authResult(loginv2.LoginResult_LOGIN_RESULT_INVALID), nil
	}
	id := []byte(e164)
	key := s.subject(loginv2.MethodKind_METHOD_KIND_PHONE, id)
	var resp *loginv2.AuthenticateResponse
	err = s.inTx(ctx, func(tx host.Tx) error {
		resp = nil
		ok, err := s.allowGlobal(ctx, tx)
		if err != nil {
			return err
		}
		if !ok {
			resp = authResult(loginv2.LoginResult_LOGIN_RESULT_RATE_LIMITED)
			return nil
		}
		row, err := s.phoneRow(ctx, tx, key)
		if err != nil {
			return err
		}
		now := s.nowMillis()
		switch {
		case row == nil || len(row.codeHash) == 0:
			resp = authResult(loginv2.LoginResult_LOGIN_RESULT_INVALID)
			return nil
		case row.expiry <= now:
			resp = authResult(loginv2.LoginResult_LOGIN_RESULT_EXPIRED)
			return s.clearCode(ctx, tx, key)
		case row.attempts <= 0:
			resp = authResult(loginv2.LoginResult_LOGIN_RESULT_EXHAUSTED)
			return nil
		case !phone.CodeMatches(row.salt, row.codeHash, req.GetCode()):
			left := row.attempts - 1
			resp = authResult(loginv2.LoginResult_LOGIN_RESULT_INVALID)
			if left <= 0 {
				resp = authResult(loginv2.LoginResult_LOGIN_RESULT_EXHAUSTED)
			}
			_, err := tx.ExecContext(ctx, s.q(`UPDATE login_phone_challenges SET attempts_remaining = ? WHERE phone_hash = ?`), left, key)
			return err
		}
		if err := s.clearCode(ctx, tx, key); err != nil {
			return err
		}
		m, err := s.findMethod(ctx, tx, loginv2.MethodKind_METHOD_KIND_PHONE, id)
		if err != nil {
			return err
		}
		ticket, pending, err := s.issueTicket(ctx, tx, loginv2.MethodKind_METHOD_KIND_PHONE, id, phone.Label(e164), nil)
		if err != nil {
			return err
		}
		if m == nil {
			resp = needsBinding(ticket, pending)
			return nil
		}
		// A bound number logs in to its account (ciphertext only) and also carries a ticket: if
		// the holder redeems it for a different account, the number moves there (reassignment).
		if resp, err = s.boundLogin(ctx, tx, m); err != nil {
			return err
		}
		resp.BindTicket, resp.BindTicketExpiresInSeconds = ticket, int64(ticketTTL.Seconds())
		return nil
	})
	return resp, err
}

// ---- Passkeys (§5.5) ---------------------------------------------------------------------------

type ceremonyRow struct {
	typ                 loginv2.CeremonyType
	session, userHandle []byte
	displayName         string
	expiry              int64
}

// takeCeremony reads and deletes the ceremony whatever happens next. Nil when unknown or
// already taken (the delete's row count decides between concurrent finishers).
func (s *service) takeCeremony(ctx context.Context, tx host.Tx, id []byte) (*ceremonyRow, error) {
	h := sha(id)
	c := &ceremonyRow{}
	var typ int64
	err := tx.QueryRowContext(ctx, s.q(`SELECT type, session_data, user_handle, display_name, expiry_millis FROM login_passkey_ceremonies WHERE ceremony_hash = ?`+s.forUpdate()), h).
		Scan(&typ, &c.session, &c.userHandle, &c.displayName, &c.expiry)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.typ = loginv2.CeremonyType(typ)
	res, err := tx.ExecContext(ctx, s.q(`DELETE FROM login_passkey_ceremonies WHERE ceremony_hash = ?`), h)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return nil, err
	}
	return c, nil
}

func (s *service) storeCeremony(ctx context.Context, typ loginv2.CeremonyType, session, userHandle []byte, displayName string) ([]byte, loginv2.LoginResult, error) {
	id := randomBytes(32)
	expiry := s.nowMillis() + ceremonyTTL.Milliseconds()
	result := loginv2.LoginResult_LOGIN_RESULT_OK
	err := s.inTx(ctx, func(tx host.Tx) error {
		result = loginv2.LoginResult_LOGIN_RESULT_OK
		ok, err := s.allowGlobal(ctx, tx)
		if err != nil {
			return err
		}
		if !ok {
			result = loginv2.LoginResult_LOGIN_RESULT_RATE_LIMITED
			return nil
		}
		_, err = tx.ExecContext(ctx, s.q(`INSERT INTO login_passkey_ceremonies(ceremony_hash, type, session_data, user_handle, display_name, expiry_millis) VALUES(?, ?, ?, ?, ?, ?)`),
			sha(id), int64(typ), session, userHandle, displayName, expiry)
		return err
	})
	if err == nil && result == loginv2.LoginResult_LOGIN_RESULT_OK {
		s.scheduleGC(expiry)
	}
	return id, result, err
}

func (s *service) beginPasskeyRegistration(ctx context.Context, req *loginv2.BeginPasskeyRegistrationRequest) (*loginv2.BeginPasskeyRegistrationResponse, error) {
	if s.rp == nil {
		return &loginv2.BeginPasskeyRegistrationResponse{Result: loginv2.LoginResult_LOGIN_RESULT_PROVIDER_UNAVAILABLE}, nil
	}
	name := strings.TrimSpace(req.GetDisplayName())
	if n := utf8.RuneCountInString(name); n < 1 || n > 64 || !utf8.ValidString(name) {
		return &loginv2.BeginPasskeyRegistrationResponse{Result: loginv2.LoginResult_LOGIN_RESULT_INVALID}, nil
	}
	userHandle := randomBytes(32)
	options, session, err := s.rp.BeginRegistration(userHandle, name)
	if err != nil {
		return nil, err
	}
	id, result, err := s.storeCeremony(ctx, loginv2.CeremonyType_CEREMONY_TYPE_REGISTRATION, session, userHandle, name)
	if err != nil || result != loginv2.LoginResult_LOGIN_RESULT_OK {
		return &loginv2.BeginPasskeyRegistrationResponse{Result: result}, err
	}
	return &loginv2.BeginPasskeyRegistrationResponse{Result: result, CeremonyId: id, OptionsJson: string(options)}, nil
}

// openCeremony is the shared Finish prologue: take the ceremony, check its type and expiry, and
// apply the PRF check. A non-OK result is final; the ceremony is consumed either way.
func (s *service) openCeremony(ctx context.Context, tx host.Tx, id []byte, credJSON string, typ loginv2.CeremonyType) (*ceremonyRow, loginv2.LoginResult, error) {
	c, err := s.takeCeremony(ctx, tx, id)
	if err != nil {
		return nil, 0, err
	}
	switch {
	case c == nil || c.typ != typ:
		return nil, loginv2.LoginResult_LOGIN_RESULT_INVALID, nil
	case c.expiry <= s.nowMillis():
		return nil, loginv2.LoginResult_LOGIN_RESULT_EXPIRED, nil
	}
	if err := passkey.CheckNoPRF([]byte(credJSON)); err != nil {
		if errors.Is(err, passkey.ErrPRFPresent) {
			// The client leaked PRF output. Nothing from this request is persisted or logged.
			afterCommit(tx, func() { s.log.Warn("login: passkey response carried PRF output; rejected") })
		}
		return nil, loginv2.LoginResult_LOGIN_RESULT_INVALID, nil
	}
	return c, loginv2.LoginResult_LOGIN_RESULT_OK, nil
}

func validCeremonyRequest(id []byte, credJSON string) bool {
	return len(id) > 0 && len(id) <= maxCeremonyID && len(credJSON) > 0 && len(credJSON) <= maxWebAuthnJSON
}

func (s *service) finishPasskeyRegistration(ctx context.Context, req *loginv2.FinishPasskeyRegistrationRequest) (*loginv2.AuthenticateResponse, error) {
	if s.rp == nil {
		return authResult(loginv2.LoginResult_LOGIN_RESULT_PROVIDER_UNAVAILABLE), nil
	}
	if !validCeremonyRequest(req.GetCeremonyId(), req.GetCredentialJson()) {
		return authResult(loginv2.LoginResult_LOGIN_RESULT_INVALID), nil
	}
	var resp *loginv2.AuthenticateResponse
	err := s.inTx(ctx, func(tx host.Tx) error {
		resp = nil
		ok, err := s.allowGlobal(ctx, tx)
		if err != nil {
			return err
		}
		if !ok {
			resp = authResult(loginv2.LoginResult_LOGIN_RESULT_RATE_LIMITED)
			return nil
		}
		c, r, err := s.openCeremony(ctx, tx, req.GetCeremonyId(), req.GetCredentialJson(), loginv2.CeremonyType_CEREMONY_TYPE_REGISTRATION)
		if err != nil || r != loginv2.LoginResult_LOGIN_RESULT_OK {
			resp = authResult(r)
			return err
		}
		reg, err := s.rp.FinishRegistration(c.session, c.userHandle, []byte(req.GetCredentialJson()))
		if err != nil {
			s.log.Info("login: passkey registration rejected", "reason", err.Error())
			resp = authResult(loginv2.LoginResult_LOGIN_RESULT_UNAUTHORIZED)
			return nil
		}
		if n := len(reg.CredentialID); n < minCredentialID || n > maxCredentialID {
			resp = authResult(loginv2.LoginResult_LOGIN_RESULT_INVALID)
			return nil
		}
		existing, err := s.findMethod(ctx, tx, loginv2.MethodKind_METHOD_KIND_PASSKEY, reg.CredentialID)
		if err != nil {
			return err
		}
		if existing != nil {
			resp = authResult(loginv2.LoginResult_LOGIN_RESULT_ALREADY_BOUND)
			return nil
		}
		pk := &loginv2.PasskeyCredentialRecord{
			CredentialId:    reg.CredentialID,
			PublicKey:       reg.PublicKey,
			AttestationType: reg.AttestationType,
			Aaguid:          reg.AAGUID,
			SignCount:       int64(reg.SignCount),
			UserHandle:      c.userHandle,
			BackupEligible:  reg.BackupEligible,
			BackupState:     reg.BackupState,
			Transports:      reg.Transports,
		}
		ticket, pending, err := s.issueTicket(ctx, tx, loginv2.MethodKind_METHOD_KIND_PASSKEY, reg.CredentialID, c.displayName, pk)
		if err != nil {
			return err
		}
		resp = needsBinding(ticket, pending)
		return nil
	})
	return resp, err
}

func (s *service) beginPasskeyAssertion(ctx context.Context, req *loginv2.BeginPasskeyAssertionRequest) (*loginv2.BeginPasskeyAssertionResponse, error) {
	if s.rp == nil {
		return &loginv2.BeginPasskeyAssertionResponse{Result: loginv2.LoginResult_LOGIN_RESULT_PROVIDER_UNAVAILABLE}, nil
	}
	ids := req.GetCredentialIds()
	if len(ids) > maxCredentialIDs {
		return &loginv2.BeginPasskeyAssertionResponse{Result: loginv2.LoginResult_LOGIN_RESULT_INVALID}, nil
	}
	for _, id := range ids {
		if len(id) == 0 || len(id) > maxCredentialID {
			return &loginv2.BeginPasskeyAssertionResponse{Result: loginv2.LoginResult_LOGIN_RESULT_INVALID}, nil
		}
	}
	options, session, err := s.rp.BeginAssertion(ids)
	if err != nil {
		return nil, err
	}
	id, result, err := s.storeCeremony(ctx, loginv2.CeremonyType_CEREMONY_TYPE_ASSERTION, session, nil, "")
	if err != nil || result != loginv2.LoginResult_LOGIN_RESULT_OK {
		return &loginv2.BeginPasskeyAssertionResponse{Result: result}, err
	}
	return &loginv2.BeginPasskeyAssertionResponse{Result: result, CeremonyId: id, OptionsJson: string(options)}, nil
}

func (s *service) finishPasskeyAssertion(ctx context.Context, req *loginv2.FinishPasskeyAssertionRequest) (*loginv2.AuthenticateResponse, error) {
	if s.rp == nil {
		return authResult(loginv2.LoginResult_LOGIN_RESULT_PROVIDER_UNAVAILABLE), nil
	}
	if !validCeremonyRequest(req.GetCeremonyId(), req.GetCredentialJson()) {
		return authResult(loginv2.LoginResult_LOGIN_RESULT_INVALID), nil
	}
	var resp *loginv2.AuthenticateResponse
	err := s.inTx(ctx, func(tx host.Tx) error {
		resp = nil
		ok, err := s.allowGlobal(ctx, tx)
		if err != nil {
			return err
		}
		if !ok {
			resp = authResult(loginv2.LoginResult_LOGIN_RESULT_RATE_LIMITED)
			return nil
		}
		c, r, err := s.openCeremony(ctx, tx, req.GetCeremonyId(), req.GetCredentialJson(), loginv2.CeremonyType_CEREMONY_TYPE_ASSERTION)
		if err != nil || r != loginv2.LoginResult_LOGIN_RESULT_OK {
			resp = authResult(r)
			return err
		}
		a, err := passkey.ParseAssertion([]byte(req.GetCredentialJson()))
		if err != nil {
			s.log.Info("login: passkey assertion rejected", "reason", err.Error())
			resp = authResult(loginv2.LoginResult_LOGIN_RESULT_UNAUTHORIZED)
			return nil
		}
		m, err := s.findMethod(ctx, tx, loginv2.MethodKind_METHOD_KIND_PASSKEY, a.CredentialID())
		if err != nil {
			return err
		}
		if m == nil || m.passkey == nil {
			// Unknown, revoked or never bound.
			resp = authResult(loginv2.LoginResult_LOGIN_RESULT_INVALID)
			return nil
		}
		if !bytes.Equal(a.UserHandle(), m.passkey.GetUserHandle()) {
			resp = authResult(loginv2.LoginResult_LOGIN_RESULT_UNAUTHORIZED)
			return nil
		}
		got, err := s.rp.FinishAssertion(c.session, a, passkey.Stored{
			CredentialID:    m.passkey.GetCredentialId(),
			PublicKey:       m.passkey.GetPublicKey(),
			UserHandle:      m.passkey.GetUserHandle(),
			AttestationType: m.passkey.GetAttestationType(),
			SignCount:       uint32(m.passkey.GetSignCount()),
			BackupEligible:  m.passkey.GetBackupEligible(),
			BackupState:     m.passkey.GetBackupState(),
		})
		if err != nil {
			s.log.Info("login: passkey assertion rejected", "reason", err.Error())
			resp = authResult(loginv2.LoginResult_LOGIN_RESULT_UNAUTHORIZED)
			return nil
		}
		pk := proto.Clone(m.passkey).(*loginv2.PasskeyCredentialRecord)
		pk.SignCount, pk.BackupState = int64(got.SignCount), got.BackupState
		m.passkey = pk
		resp, err = s.boundLogin(ctx, tx, m)
		return err
	})
	return resp, err
}
