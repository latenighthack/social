package signing

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"errors"

	commonv1 "github.com/latenighthack/social/go/gen/common/v1"
)

const gcmNonceLength = 12

// Seal mirrors Sealing.seal: a fresh AES-256 content key encrypts payload; the content key is
// wrapped under sha256(ECDH(ephemeral, recipient)). AES-GCM output is nonce(12) ‖ ciphertext ‖ tag.
func Seal(recipient *ecdsa.PublicKey, payload []byte) (*commonv1.SealedEnvelope, error) {
	ephemeral, err := GenerateKey()
	if err != nil {
		return nil, err
	}
	kek, err := sharedKey(ephemeral, &ecdsa.PublicKey{Curve: recipient.Curve, X: recipient.X, Y: recipient.Y})
	if err != nil {
		return nil, err
	}
	contentKey := make([]byte, 32)
	if _, err := rand.Read(contentKey); err != nil {
		return nil, err
	}
	wrapped, err := gcmSeal(kek, contentKey)
	if err != nil {
		return nil, err
	}
	ciphertext, err := gcmSeal(contentKey, payload)
	if err != nil {
		return nil, err
	}
	return &commonv1.SealedEnvelope{EphemeralPublicKey: EncodePublicKey(&ephemeral.PublicKey), WrappedKey: wrapped, Ciphertext: ciphertext}, nil
}

// Unseal opens an envelope with the recipient's private key. Like Sealing.unsealWith it fails
// (non-nil error) for any envelope that is not for this key or has been altered.
func Unseal(recipient *ecdsa.PrivateKey, env *commonv1.SealedEnvelope) ([]byte, error) {
	if env == nil {
		return nil, errors.New("signing: nil envelope")
	}
	eph, err := DecodePublicKey(env.GetEphemeralPublicKey())
	if err != nil {
		return nil, err
	}
	kek, err := sharedKey(recipient, eph)
	if err != nil {
		return nil, err
	}
	contentKey, err := gcmOpen(kek, env.GetWrappedKey())
	if err != nil {
		return nil, err
	}
	if len(contentKey) != 16 && len(contentKey) != 24 && len(contentKey) != 32 {
		return nil, errors.New("signing: bad content key length")
	}
	return gcmOpen(contentKey, env.GetCiphertext())
}

// sharedKey = sha256(x-coordinate of ECDH(priv, pub)).
func sharedKey(priv *ecdsa.PrivateKey, pub *ecdsa.PublicKey) ([]byte, error) {
	p, err := priv.ECDH()
	if err != nil {
		return nil, err
	}
	q, err := pub.ECDH()
	if err != nil {
		return nil, err
	}
	secret, err := p.ECDH(q)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(secret)
	return sum[:], nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func gcmSeal(key, plain []byte) ([]byte, error) {
	g, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcmNonceLength)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return g.Seal(nonce, nonce, plain, nil), nil
}

func gcmOpen(key, boxed []byte) ([]byte, error) {
	g, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	if len(boxed) < gcmNonceLength+g.Overhead() {
		return nil, errors.New("signing: ciphertext too short")
	}
	return g.Open(nil, boxed[:gcmNonceLength], boxed[gcmNonceLength:], nil)
}
