package rooms

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"

	commonv1 "github.com/latenighthack/social/go/gen/common/v1"
	roomsv1 "github.com/latenighthack/social/go/gen/rooms/v1"
	"google.golang.org/protobuf/proto"
)

// publicKeyedMarker terminates a public-keyed room id: <33-byte compressed secp256r1 key> || 0x6B
// (lockers RoomKeying.publicKeyed).
const publicKeyedMarker byte = 0x6B

const (
	gcmNonceSize = 12
	gcmTagSize   = 16
	// recordAAD is the AAD prefix of an encrypted invite-code record; the lookup key is appended.
	recordAAD = "social/invite-code/v1"
)

// compress returns the 33-byte SEC1 compressed form of an uncompressed P-256 public key.
func compress(pub *ecdh.PublicKey) []byte {
	raw := pub.Bytes() // 0x04 || X || Y
	out := make([]byte, 33)
	out[0] = 2 + (raw[64] & 1)
	copy(out[1:], raw[1:33])
	return out
}

// decodePublicKey accepts the encodings Kotlin's Secp256r1PublicKey.decode does for valid points:
// 33-byte compressed and 65-byte uncompressed. Off-curve points are rejected.
func decodePublicKey(b []byte) (*ecdh.PublicKey, error) {
	switch {
	case len(b) == 33 && (b[0] == 2 || b[0] == 3):
		x, y := elliptic.UnmarshalCompressed(elliptic.P256(), b)
		if x == nil {
			return nil, errors.New("invalid P-256 public key")
		}
		un := make([]byte, 65)
		un[0] = 4
		x.FillBytes(un[1:33])
		y.FillBytes(un[33:65])
		return ecdh.P256().NewPublicKey(un)
	case len(b) == 65 && b[0] == 4:
		return ecdh.P256().NewPublicKey(b)
	}
	return nil, errors.New("invalid P-256 public key encoding")
}

// privateKeyFromRaw mirrors Secp256r1KeyPair.fromPrivateKey: exactly 32 bytes, non-zero, below n.
func privateKeyFromRaw(raw []byte) (*ecdh.PrivateKey, error) {
	if len(raw) != 32 {
		return nil, errors.New("invalid P-256 private key scalar")
	}
	return ecdh.P256().NewPrivateKey(raw)
}

// keyMatchesRoom reports whether privateKey is the shared key of the public-keyed room roomID.
func keyMatchesRoom(privateKey, roomID []byte) bool {
	priv, err := privateKeyFromRaw(privateKey)
	if err != nil {
		return false
	}
	want := append(compress(priv.PublicKey()), publicKeyedMarker)
	return bytes.Equal(want, roomID)
}

// gcmSeal is AES-GCM with a random 12-byte nonce, output nonce || ciphertext || tag (ktcrypto
// AES.GCM.encrypt).
func gcmSeal(key, plaintext, aad []byte) ([]byte, error) {
	aead, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcmNonceSize, gcmNonceSize+len(plaintext)+gcmTagSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return aead.Seal(nonce, nonce, plaintext, aad), nil
}

func gcmOpen(key, sealed, aad []byte) ([]byte, error) {
	if len(sealed) < gcmNonceSize+gcmTagSize {
		return nil, errors.New("ciphertext too short")
	}
	aead, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	return aead.Open(nil, sealed[:gcmNonceSize], sealed[gcmNonceSize:], aad)
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// seal is common/domain Sealing.seal: an ephemeral key's ECDH with the recipient, hashed with
// SHA-256, wraps a fresh AES-256 content key that encrypts the payload.
func seal(recipientPublicKey, payload []byte) (*commonv1.SealedEnvelope, error) {
	recipient, err := decodePublicKey(recipientPublicKey)
	if err != nil {
		return nil, err
	}
	ephemeral, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	shared, err := ephemeral.ECDH(recipient)
	if err != nil {
		return nil, err
	}
	kek := sha256.Sum256(shared)
	contentKey := make([]byte, 32)
	if _, err := rand.Read(contentKey); err != nil {
		return nil, err
	}
	wrapped, err := gcmSeal(kek[:], contentKey, nil)
	if err != nil {
		return nil, err
	}
	ct, err := gcmSeal(contentKey, payload, nil)
	if err != nil {
		return nil, err
	}
	return &commonv1.SealedEnvelope{EphemeralPublicKey: compress(ephemeral.PublicKey()), WrappedKey: wrapped, Ciphertext: ct}, nil
}

// unseal opens an envelope with the recipient's private key (Kotlin: ECDH then Sealing.unsealWith).
func unseal(recipientPrivateKey []byte, env *commonv1.SealedEnvelope) ([]byte, error) {
	priv, err := privateKeyFromRaw(recipientPrivateKey)
	if err != nil {
		return nil, err
	}
	eph, err := decodePublicKey(env.GetEphemeralPublicKey())
	if err != nil {
		return nil, err
	}
	shared, err := priv.ECDH(eph)
	if err != nil {
		return nil, err
	}
	kek := sha256.Sum256(shared)
	contentKey, err := gcmOpen(kek[:], env.GetWrappedKey(), nil)
	if err != nil {
		return nil, err
	}
	return gcmOpen(contentKey, env.GetCiphertext(), nil)
}

// lookupKey is SHA-256 of the raw invite code; the code itself is never stored.
func lookupKey(code []byte) []byte {
	sum := sha256.Sum256(code)
	return sum[:]
}

// encryptSecret is DurableInviteCodeStore.encode: nonce(12) || AES-GCM(masterKey, secret) with
// AAD "social/invite-code/v1" || lookupKey. It returns InviteCodeRecord.ciphertext.
func encryptSecret(masterKey, id []byte, secret *roomsv1.InviteCodeSecret) ([]byte, error) {
	plain, err := proto.Marshal(secret)
	if err != nil {
		return nil, err
	}
	return gcmSeal(masterKey, plain, append([]byte(recordAAD), id...))
}

// decryptSecret is DurableInviteCodeStore.decode.
func decryptSecret(masterKey, id, ciphertext []byte) (*roomsv1.InviteCodeSecret, error) {
	if len(ciphertext) < gcmNonceSize+gcmTagSize {
		return nil, fmt.Errorf("invite code record too short (%d bytes)", len(ciphertext))
	}
	plain, err := gcmOpen(masterKey, ciphertext, append([]byte(recordAAD), id...))
	if err != nil {
		return nil, fmt.Errorf("invite code record: %w", err)
	}
	secret := &roomsv1.InviteCodeSecret{}
	if err := proto.Unmarshal(plain, secret); err != nil {
		return nil, err
	}
	return secret, nil
}
