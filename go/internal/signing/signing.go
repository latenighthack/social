// Package signing verifies (and, for tests, produces) Social's SignedContent envelope and the
// SealedEnvelope sealing primitive. It mirrors common/domain (SignedContent.kt, Sealing.kt) byte
// for byte; golden fixtures under testdata are shared with the Kotlin tests.
//
// Behaviours inherited from the Kotlin implementation (ktcrypto 0.0.9 on the JVM):
//   - the transcript is PAE(label, content, previousSignature): three fields, each an 8-byte
//     big-endian length followed by its bytes, with the int64 label itself encoded as 8 bytes;
//   - ECDSA is P-256 over SHA-256 of the transcript, signature is raw 64-byte r‖s;
//   - high-S signatures are accepted (no malleability check);
//   - signer_key_hash is checked against the expected key as a consistency guard.
package signing

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"math/big"

	commonv1 "github.com/latenighthack/social/go/gen/common/v1"
)

// Signed-content labels (docs/keyspaces.md). Labels are a global allocation.
const (
	LabelProfileDisclosure  int64 = 1
	LabelRoomInfoDisclosure int64 = 2
	LabelMessage            int64 = 3
	LabelReadReceipt        int64 = 4
	LabelTyping             int64 = 5
	LabelDirectInvite       int64 = 6
	// LabelAccountAuthorization signs login.v2 AccountAuthorization payloads (docs/go/login-v2.md §3).
	LabelAccountAuthorization int64 = 7
)

// Labels lists every allocated label.
var Labels = []int64{LabelProfileDisclosure, LabelRoomInfoDisclosure, LabelMessage, LabelReadReceipt, LabelTyping, LabelDirectInvite, LabelAccountAuthorization}

const (
	// KeyHashLength is the length of signer_key_hash: the first 16 bytes of sha256(compressed key).
	KeyHashLength = 16
	// SignatureLength is the raw r‖s length.
	SignatureLength = 64
)

// EncodePublicKey returns the 33-byte SEC1 compressed encoding.
func EncodePublicKey(k *ecdsa.PublicKey) []byte {
	return elliptic.MarshalCompressed(elliptic.P256(), k.X, k.Y)
}

// DecodePublicKey parses a 33-byte compressed P-256 point, rejecting anything off the curve.
func DecodePublicKey(b []byte) (*ecdsa.PublicKey, error) {
	if len(b) != 33 {
		return nil, errors.New("signing: compressed P-256 public key must be 33 bytes")
	}
	x, y := elliptic.UnmarshalCompressed(elliptic.P256(), b)
	if x == nil {
		return nil, errors.New("signing: invalid P-256 public key")
	}
	return &ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}, nil
}

// PrivateKeyFromScalar builds a key from a 32-byte big-endian scalar (Kotlin's Secp256r1KeyPair.fromPrivateKey).
func PrivateKeyFromScalar(raw []byte) (*ecdsa.PrivateKey, error) {
	d := new(big.Int).SetBytes(raw)
	curve := elliptic.P256()
	if d.Sign() == 0 || d.Cmp(curve.Params().N) >= 0 {
		return nil, errors.New("signing: invalid P-256 scalar")
	}
	k := &ecdsa.PrivateKey{D: d}
	k.Curve = curve
	k.X, k.Y = curve.ScalarBaseMult(d.FillBytes(make([]byte, 32)))
	return k, nil
}

// GenerateKey creates a fresh P-256 key.
func GenerateKey() (*ecdsa.PrivateKey, error) { return ecdsa.GenerateKey(elliptic.P256(), rand.Reader) }

// KeyHash is the signer_key_hash hint for key.
func KeyHash(key *ecdsa.PublicKey) []byte {
	sum := sha256.Sum256(EncodePublicKey(key))
	return sum[:KeyHashLength]
}

// Transcript is the exact byte string fed to ECDSA: label as 8-byte big-endian int64, then
// content, then the previous signature, each of the latter two length-prefixed by 8 bytes.
// The label is also length-prefixed (as an 8-byte field), matching the Kotlin helper.
func Transcript(label int64, content, previousSignature []byte) []byte {
	out := make([]byte, 0, 8+8+8+8+len(content)+8+len(previousSignature))
	out = appendBE(out, 8)
	out = appendBE(out, uint64(label))
	out = appendBE(out, uint64(len(content)))
	out = append(out, content...)
	out = appendBE(out, uint64(len(previousSignature)))
	out = append(out, previousSignature...)
	return out
}

func appendBE(b []byte, v uint64) []byte {
	return append(b, byte(v>>56), byte(v>>48), byte(v>>40), byte(v>>32), byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
}

// Verify checks a single-signer envelope against key under label. Like the Kotlin verify it
// requires exactly one signature, whose key-hash hint must match key.
func Verify(sc *commonv1.SignedContent, label int64, key *ecdsa.PublicKey) bool {
	if sc == nil || key == nil || len(sc.GetSignatures()) != 1 {
		return false
	}
	return verifyRung(sc.GetContent(), label, nil, sc.GetSignatures()[0], key)
}

// VerifyLadder checks a ladder: signature[i] verifies under keys[i] over a transcript folding in
// the raw bytes of signature[i-1]. The number of signatures must equal len(keys) (and be >0).
// The Kotlin implementation has no ladder verifier yet; this follows signing.proto's description.
func VerifyLadder(sc *commonv1.SignedContent, label int64, keys []*ecdsa.PublicKey) bool {
	if sc == nil || len(keys) == 0 || len(sc.GetSignatures()) != len(keys) {
		return false
	}
	var prev []byte
	for i, sig := range sc.GetSignatures() {
		if !verifyRung(sc.GetContent(), label, prev, sig, keys[i]) {
			return false
		}
		prev = sig.GetSignature()
	}
	return true
}

func verifyRung(content []byte, label int64, prev []byte, sig *commonv1.SignedContent_Signature, key *ecdsa.PublicKey) bool {
	if sig == nil || key == nil {
		return false
	}
	want := KeyHash(key)
	if string(sig.GetSignerKeyHash()) != string(want) {
		return false
	}
	raw := sig.GetSignature()
	if len(raw) != SignatureLength {
		return false
	}
	digest := sha256.Sum256(Transcript(label, content, prev))
	r := new(big.Int).SetBytes(raw[:32])
	s := new(big.Int).SetBytes(raw[32:])
	return ecdsa.Verify(key, digest[:], r, s)
}

// Sign wraps content with one signature (for tests and Go-side producers).
func Sign(key *ecdsa.PrivateKey, label int64, content []byte) (*commonv1.SignedContent, error) {
	return SignLadder([]*ecdsa.PrivateKey{key}, label, content)
}

// SignLadder produces an envelope with one signature per key, each folding in the previous.
func SignLadder(keys []*ecdsa.PrivateKey, label int64, content []byte) (*commonv1.SignedContent, error) {
	out := &commonv1.SignedContent{Content: content}
	var prev []byte
	for _, k := range keys {
		digest := sha256.Sum256(Transcript(label, content, prev))
		r, s, err := ecdsa.Sign(rand.Reader, k, digest[:])
		if err != nil {
			return nil, err
		}
		raw := make([]byte, SignatureLength)
		r.FillBytes(raw[:32])
		s.FillBytes(raw[32:])
		out.Signatures = append(out.Signatures, &commonv1.SignedContent_Signature{SignerKeyHash: KeyHash(&k.PublicKey), Signature: raw})
		prev = raw
	}
	return out, nil
}
