package login

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"sort"

	loginv2 "github.com/latenighthack/social/go/gen/login/v2"
	"github.com/latenighthack/social/go/internal/host"
)

// Identifiers at rest (docs/go/login-v2.md §6.1). A provider subject, phone number or credential
// id is stored only as
//
//	HMAC-SHA256(identifier key, PAE("social/login/v2/subject", i64(kind), id))
//
// beside the key's version. Lookups try the current key, then previous keys (newest first), and
// re-key a row found under an old key, so the (kind, subject) unique constraint keeps working
// across a rotation.

const subjectDomain = "social/login/v2/subject"

func pae(fields ...[]byte) []byte {
	var out []byte
	for _, f := range fields {
		out = binary.BigEndian.AppendUint64(out, uint64(len(f)))
		out = append(out, f...)
	}
	return out
}

func i64(v int64) []byte { return binary.BigEndian.AppendUint64(nil, uint64(v)) }

func subjectHMAC(key []byte, kind loginv2.MethodKind, id []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(pae([]byte(subjectDomain), i64(int64(kind)), id))
	return m.Sum(nil)
}

// subject is id's keyed identifier under the current key.
func (s *service) subject(kind loginv2.MethodKind, id []byte) []byte {
	return subjectHMAC(s.cfg.IdentifierKey, kind, id)
}

func (s *service) keyVersion() int64 { return int64(s.cfg.IdentifierKeyVersion) }

// findMethod looks up the method bound to (kind, id) under the current and then previous keys,
// re-keying a hit under an old key to the current one. Nil when unbound.
func (s *service) findMethod(ctx context.Context, tx host.Tx, kind loginv2.MethodKind, id []byte) (*methodRow, error) {
	m, err := s.methodBySubject(ctx, tx, kind, s.subject(kind, id), true)
	if err != nil || m != nil {
		return m, err
	}
	versions := make([]int, 0, len(s.cfg.PreviousIdentifierKeys))
	for v := range s.cfg.PreviousIdentifierKeys {
		versions = append(versions, v)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(versions)))
	for _, v := range versions {
		m, err := s.methodBySubject(ctx, tx, kind, subjectHMAC(s.cfg.PreviousIdentifierKeys[v], kind, id), true)
		if err != nil {
			return nil, err
		}
		if m == nil {
			continue
		}
		cur := s.subject(kind, id)
		if _, err := tx.ExecContext(ctx, s.q(`UPDATE login_methods SET subject = ?, subject_key_version = ? WHERE method_id = ?`), cur, s.keyVersion(), m.id); err != nil {
			return nil, err
		}
		m.subject, m.keyVersion = cur, s.keyVersion()
		return m, nil
	}
	return nil, nil
}
