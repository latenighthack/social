package rooms

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	roomsv1 "github.com/latenighthack/social/go/gen/rooms/v1"
	"github.com/latenighthack/social/go/internal/host"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const codeBytes = 32

// service is the Join gRPC service (Kotlin JoinServiceImpl + DurableInviteCodeStore).
//
// Every operation is one transaction. The invite-code row is read with SELECT ... FOR UPDATE on
// Postgres (SQLite serializes writers), so redemption, revocation and use-spending on one code are
// linearized. The per-use ledger's (lookup_key, use_seq) primary key is the SQL backstop: two
// transactions can never spend the same use.
type service struct {
	roomsv1.UnimplementedJoinServer
	masterKey []byte
	deps      host.HostDeps
	bound     bool
}

func (s *service) bind(deps host.HostDeps) { s.deps = deps; s.bound = true }

func (s *service) ready() error {
	if !s.bound {
		return status.Error(codes.Unavailable, "rooms extension not started")
	}
	return nil
}

func (s *service) count(op string, result roomsv1.JoinResult) {
	if s.deps.Metrics != nil {
		s.deps.Metrics.Inc("rooms."+op, "result", result.String())
	}
}

// q rewrites ? placeholders to $n on Postgres.
func (s *service) q(query string) string {
	if s.deps.Dialect != host.Postgres {
		return query
	}
	var b strings.Builder
	n := 0
	for _, r := range query {
		if r == '?' {
			n++
			b.WriteString("$" + strconv.Itoa(n))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// inTx runs fn in one host transaction. The host serializes writers (BEGIN IMMEDIATE on SQLite) and
// row-locks on Postgres, so no contention retry is needed here.
func (s *service) inTx(ctx context.Context, fn func(host.Tx) error) error {
	return s.deps.DB.InTx(ctx, fn)
}

func (s *service) lock() string {
	if s.deps.Dialect == host.Postgres {
		return " FOR UPDATE"
	}
	return ""
}

// load returns the decrypted secret for id, or nil when the code is unknown or expired. Like the
// Kotlin durable store, a code whose expiry has passed reads as absent, so callers cannot tell an
// expired code from one that never existed. The expired row is deleted here, in the caller's
// transaction (lazy expiry; there is no periodic sweep). Callers must commit when load returns nil.
func (s *service) load(ctx context.Context, tx host.Tx, id []byte) (*roomsv1.InviteCodeSecret, error) {
	var ct []byte
	err := tx.QueryRowContext(ctx, s.q(`SELECT ciphertext FROM rooms_invite_codes WHERE lookup_key = ?`+s.lock()), id).Scan(&ct)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	secret, err := decryptSecret(s.masterKey, id, ct)
	if err != nil {
		return nil, err
	}
	if s.expired(secret) {
		if err := s.remove(ctx, tx, id); err != nil {
			return nil, err
		}
		return nil, nil
	}
	return secret, nil
}

// remove deletes a code and its use ledger.
func (s *service) remove(ctx context.Context, tx host.Tx, id []byte) error {
	if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM rooms_invite_code_uses WHERE lookup_key = ?`), id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, s.q(`DELETE FROM rooms_invite_codes WHERE lookup_key = ?`), id)
	return err
}

// inviteeKey identifies a joiner within one code's ledger: HMAC(masterKey, code id || profile id).
// The join request carries no request id, so the invitee profile id (the member identity) is the
// retry key. It is keyed so the unencrypted ledger does not reveal which profile joined.
func (s *service) inviteeKey(id, profile []byte) []byte {
	m := hmac.New(sha256.New, s.masterKey)
	m.Write([]byte("social/invite-use/v1"))
	m.Write(id)
	m.Write(profile)
	return m.Sum(nil)
}

func (s *service) expired(secret *roomsv1.InviteCodeSecret) bool {
	return secret.GetExpiryMillis() != 0 && secret.GetExpiryMillis() <= s.deps.Clock.Now().UnixMilli()
}

func (s *service) CreateInviteCode(ctx context.Context, req *roomsv1.CreateInviteCodeRequest) (*roomsv1.CreateInviteCodeResponse, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	resp, err := s.create(ctx, req)
	if err == nil {
		s.count("createInviteCode", resp.Result)
	}
	return resp, err
}

func (s *service) create(ctx context.Context, req *roomsv1.CreateInviteCodeRequest) (*roomsv1.CreateInviteCodeResponse, error) {
	if !keyMatchesRoom(req.GetGroupPrivateKey(), req.GetRoomId()) {
		return &roomsv1.CreateInviteCodeResponse{Result: roomsv1.JoinResult_JOIN_RESULT_UNAUTHORIZED}, nil
	}
	code := make([]byte, codeBytes)
	if _, err := rand.Read(code); err != nil {
		return nil, err
	}
	policy := req.GetPolicy()
	secret := &roomsv1.InviteCodeSecret{
		RoomId:           req.GetRoomId(),
		GroupPrivateKey:  req.GetGroupPrivateKey(),
		ExpiryMillis:     policy.GetExpiryMillis(),
		MaxUses:          policy.GetMaxUses(),
		AllowedProfileId: policy.GetAllowedProfileId(),
		RemainingUses:    policy.GetMaxUses(),
	}
	id := lookupKey(code)
	ct, err := encryptSecret(s.masterKey, id, secret)
	if err != nil {
		return nil, err
	}
	// Codes are immutable: the primary key makes a collision an error, never an overwrite.
	err = s.inTx(ctx, func(tx host.Tx) error {
		_, err := tx.ExecContext(ctx, s.q(`INSERT INTO rooms_invite_codes(lookup_key, ciphertext) VALUES(?, ?)`), id, ct)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("store invite code: %w", err)
	}
	return &roomsv1.CreateInviteCodeResponse{Result: roomsv1.JoinResult_JOIN_RESULT_OK, Code: &roomsv1.InviteCode{Value: code}}, nil
}

func (s *service) Join(ctx context.Context, req *roomsv1.JoinRequest) (*roomsv1.JoinResponse, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	resp, err := s.join(ctx, req)
	if err == nil {
		s.count("join", resp.Result)
	}
	return resp, err
}

func joinResult(r roomsv1.JoinResult) *roomsv1.JoinResponse { return &roomsv1.JoinResponse{Result: r} }

func (s *service) join(ctx context.Context, req *roomsv1.JoinRequest) (*roomsv1.JoinResponse, error) {
	if req.GetCode() == nil {
		return joinResult(roomsv1.JoinResult_JOIN_RESULT_INVALID_CODE), nil
	}
	id := lookupKey(req.GetCode().GetValue())
	var resp *roomsv1.JoinResponse
	err := s.inTx(ctx, func(tx host.Tx) error {
		resp = nil
		// Unknown and expired codes both read as absent (INVALID_CODE), so a caller cannot learn
		// that an expired code exists; load deletes an expired row as it is encountered.
		rec, err := s.load(ctx, tx, id)
		if err != nil {
			return err
		}
		if rec == nil {
			resp = joinResult(roomsv1.JoinResult_JOIN_RESULT_INVALID_CODE)
			return nil
		}
		if len(rec.GetAllowedProfileId()) != 0 && string(rec.GetAllowedProfileId()) != string(req.GetInviteeProfileId()) {
			resp = joinResult(roomsv1.JoinResult_JOIN_RESULT_NOT_ALLOWED)
			return nil
		}
		// Seal before consuming a use: a malformed profile key must not burn a use.
		payload, err := proto.Marshal(&roomsv1.Invite{Kind: roomsv1.RoomKind_ROOM_KIND_GROUP, RoomId: rec.GetRoomId(), GroupPrivateKey: rec.GetGroupPrivateKey()})
		if err != nil {
			return err
		}
		sealed, err := seal(req.GetInviteeProfileId(), payload)
		if err != nil {
			resp = joinResult(roomsv1.JoinResult_JOIN_RESULT_NOT_ALLOWED)
			return nil
		}
		if rec.GetMaxUses() != 0 {
			// A profile that already holds a use of this code is retrying (or re-joining): answer
			// again without spending another use, even if the code has since been exhausted.
			invitee := s.inviteeKey(id, req.GetInviteeProfileId())
			var seen int
			err := tx.QueryRowContext(ctx, s.q(`SELECT 1 FROM rooms_invite_code_uses WHERE lookup_key = ? AND invitee_hash = ?`), id, invitee).Scan(&seen)
			if err == nil {
				resp = &roomsv1.JoinResponse{Result: roomsv1.JoinResult_JOIN_RESULT_OK, SealedInvite: sealed}
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if rec.GetRemainingUses() <= 0 {
				resp = joinResult(roomsv1.JoinResult_JOIN_RESULT_EXHAUSTED)
				return nil
			}
			rec.RemainingUses--
			ct, err := encryptSecret(s.masterKey, id, rec)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, s.q(`UPDATE rooms_invite_codes SET ciphertext = ? WHERE lookup_key = ?`), ct, id); err != nil {
				return err
			}
			// use_seq counts spent uses (1..max_uses); the primary key rejects a double spend.
			if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO rooms_invite_code_uses(lookup_key, use_seq, used_at_millis, invitee_hash) VALUES(?, ?, ?, ?)`),
				id, rec.GetMaxUses()-rec.GetRemainingUses(), s.deps.Clock.Now().UnixMilli(), invitee); err != nil {
				return err
			}
		}
		resp = &roomsv1.JoinResponse{Result: roomsv1.JoinResult_JOIN_RESULT_OK, SealedInvite: sealed}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (s *service) RevokeInviteCode(ctx context.Context, req *roomsv1.RevokeInviteCodeRequest) (*roomsv1.RevokeInviteCodeResponse, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	result := roomsv1.JoinResult_JOIN_RESULT_INVALID_CODE
	if req.GetCode() != nil {
		id := lookupKey(req.GetCode().GetValue())
		err := s.inTx(ctx, func(tx host.Tx) error {
			result = roomsv1.JoinResult_JOIN_RESULT_INVALID_CODE
			// Durable-store semantics: an expired code reads as absent, so it cannot be revoked.
			rec, err := s.load(ctx, tx, id)
			if err != nil || rec == nil {
				return err
			}
			if !keyMatchesRoom(req.GetGroupPrivateKey(), rec.GetRoomId()) {
				result = roomsv1.JoinResult_JOIN_RESULT_UNAUTHORIZED
				return nil
			}
			if err := s.remove(ctx, tx, id); err != nil {
				return err
			}
			result = roomsv1.JoinResult_JOIN_RESULT_OK
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	s.count("revokeInviteCode", result)
	return &roomsv1.RevokeInviteCodeResponse{Result: result}, nil
}
