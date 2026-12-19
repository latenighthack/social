package signing

import (
	"crypto/ecdsa"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	commonv1 "github.com/latenighthack/social/go/gen/common/v1"
	"google.golang.org/protobuf/proto"
)

// SOCIAL_WRITE_FIXTURES=1 regenerates go_signed.json and go_sealed.json (randomized signatures,
// so they are only rewritten on request). Kotlin verifies those files in SigningFixturesTest.

type vector struct {
	Name          string   `json:"name"`
	Mode          string   `json:"mode"`
	Label         int64    `json:"label"`
	PublicKeys    []string `json:"public_keys_hex"`
	SignedContent string   `json:"signed_content_hex"`
	Expect        bool     `json:"expect"`
	Note          string   `json:"note,omitempty"`
	KotlinAccepts *bool    `json:"kotlin_accepts,omitempty"`
}

type sealVector struct {
	Name          string `json:"name"`
	RecipientPriv string `json:"recipient_private_hex"`
	RecipientPub  string `json:"recipient_public_hex"`
	Payload       string `json:"payload_hex"`
	Ephemeral     string `json:"ephemeral_public_key_hex"`
	WrappedKey    string `json:"wrapped_key_hex"`
	Ciphertext    string `json:"ciphertext_hex"`
	ExpectOK      bool   `json:"expect_ok"`
}

type file[T any] struct {
	Version int `json:"version"`
	Vectors []T `json:"vectors"`
}

func writing() bool { return os.Getenv("SOCIAL_WRITE_FIXTURES") == "1" }

func load[T any](t *testing.T, name string) []T {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("%v (generate with SOCIAL_WRITE_FIXTURES=1)", err)
	}
	var f file[T]
	if err := json.Unmarshal(b, &f); err != nil || len(f.Vectors) == 0 {
		t.Fatalf("%s: %v (%d vectors)", name, err, len(f.Vectors))
	}
	return f.Vectors
}

func save[T any](t *testing.T, name string, v []T) {
	t.Helper()
	b, err := json.MarshalIndent(file[T]{1, v}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("testdata", name), append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// goVerdict is what the Go verifier says about a vector. Unparseable protobuf, undecodable keys
// and ladders of the wrong length are all plain rejections.
func goVerdict(t *testing.T, v vector) bool {
	t.Helper()
	var keys []*ecdsa.PublicKey
	for _, k := range v.PublicKeys {
		pk, err := DecodePublicKey(unhex(t, k))
		if err != nil {
			t.Fatalf("%s: key: %v", v.Name, err)
		}
		keys = append(keys, pk)
	}
	sc := &commonv1.SignedContent{}
	if err := proto.Unmarshal(unhex(t, v.SignedContent), sc); err != nil {
		return false
	}
	switch v.Mode {
	case "single":
		return len(keys) == 1 && Verify(sc, v.Label, keys[0])
	case "ladder":
		return VerifyLadder(sc, v.Label, keys)
	}
	t.Fatalf("%s: mode %q", v.Name, v.Mode)
	return false
}

func TestKotlinSignedFixtures(t *testing.T) {
	for _, v := range load[vector](t, "kotlin_signed.json") {
		t.Run(v.Name, func(t *testing.T) {
			if got := goVerdict(t, v); got != v.Expect {
				t.Fatalf("Go verdict %v, want %v (%s)", got, v.Expect, v.Note)
			}
		})
	}
}

func TestGoSignedFixtures(t *testing.T) {
	if writing() {
		save(t, "go_signed.json", buildGoSigned(t))
	}
	for _, v := range load[vector](t, "go_signed.json") {
		t.Run(v.Name, func(t *testing.T) {
			if got := goVerdict(t, v); got != v.Expect {
				t.Fatalf("Go verdict %v, want %v (%s)", got, v.Expect, v.Note)
			}
		})
	}
}

func fixedKey(t *testing.T, seed int) *ecdsa.PrivateKey {
	t.Helper()
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(seed*37 + i + 3)
	}
	raw[0] = 0x21
	k, err := PrivateKeyFromScalar(raw)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func buildGoSigned(t *testing.T) []vector {
	alice, bob, carol := fixedKey(t, 1), fixedKey(t, 2), fixedKey(t, 3)
	var out []vector
	pubHex := func(ks ...*ecdsa.PrivateKey) []string {
		var h []string
		for _, k := range ks {
			h = append(h, hex.EncodeToString(EncodePublicKey(&k.PublicKey)))
		}
		return h
	}
	add := func(name, mode string, label int64, ks []*ecdsa.PrivateKey, sc *commonv1.SignedContent, expect bool, note string) {
		b, err := proto.Marshal(sc)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, vector{Name: name, Mode: mode, Label: label, PublicKeys: pubHex(ks...), SignedContent: hex.EncodeToString(b), Expect: expect, Note: note})
	}
	must := func(sc *commonv1.SignedContent, err error) *commonv1.SignedContent {
		if err != nil {
			t.Fatal(err)
		}
		return sc
	}
	for _, l := range Labels {
		c := []byte("go label content \xc3\xa9\x00\xff")
		add("single_label_"+itoa(l), "single", l, []*ecdsa.PrivateKey{alice}, must(Sign(alice, l, c)), true, "")
		add("single_empty_content_label_"+itoa(l), "single", l, []*ecdsa.PrivateKey{alice}, must(Sign(alice, l, nil)), true, "")
		add("ladder2_label_"+itoa(l), "ladder", l, []*ecdsa.PrivateKey{alice, bob}, must(SignLadder([]*ecdsa.PrivateKey{alice, bob}, l, c)), true, "")
		add("ladder3_label_"+itoa(l), "ladder", l, []*ecdsa.PrivateKey{alice, bob, carol}, must(SignLadder([]*ecdsa.PrivateKey{alice, bob, carol}, l, c)), true, "")
	}
	c := []byte("go negatives")
	good := must(Sign(alice, 3, c))
	sig := good.Signatures[0]
	clone := func() *commonv1.SignedContent { return proto.Clone(good).(*commonv1.SignedContent) }
	one := []*ecdsa.PrivateKey{alice}
	flip := clone()
	flip.Signatures[0].Signature[5] ^= 1
	add("bad_signature_bitflip", "single", 3, one, flip, false, "")
	add("wrong_label", "single", 4, one, good, false, "")
	add("wrong_key", "single", 3, []*ecdsa.PrivateKey{bob}, good, false, "")
	hint := clone()
	hint.Signatures[0].SignerKeyHash = KeyHash(&bob.PublicKey)
	add("wrong_hash_hint", "single", 3, one, hint, false, "")
	trunc := clone()
	trunc.Signatures[0].Signature = sig.Signature[:63]
	add("signature_truncated_63", "single", 3, one, trunc, false, "")
	tampered := clone()
	tampered.Content = []byte("other")
	add("tampered_content", "single", 3, one, tampered, false, "")
	add("two_signatures_in_single_mode", "single", 3, one, must(SignLadder([]*ecdsa.PrivateKey{alice, bob}, 3, c)), false, "")
	lad := must(SignLadder([]*ecdsa.PrivateKey{alice, bob}, 3, c))
	swapped := &commonv1.SignedContent{Content: c, Signatures: []*commonv1.SignedContent_Signature{lad.Signatures[1], lad.Signatures[0]}}
	add("ladder_wrong_order", "ladder", 3, []*ecdsa.PrivateKey{bob, alice}, swapped, false, "")
	indep := &commonv1.SignedContent{Content: c, Signatures: []*commonv1.SignedContent_Signature{lad.Signatures[0], must(Sign(bob, 3, c)).Signatures[0]}}
	add("ladder_independent_signatures", "ladder", 3, []*ecdsa.PrivateKey{alice, bob}, indep, false, "")
	// high-S: valid by Kotlin's rules, so Go accepts it too.
	n := alice.Curve.Params().N
	hs := clone()
	s := new(bigInt).SetBytes(sig.Signature[32:])
	s.Sub(n, s).FillBytes(hs.Signatures[0].Signature[32:])
	add("high_s_accepted", "single", 3, one, hs, true, "parity with Kotlin: low-S is not enforced")
	return out
}

func TestKotlinSealedFixtures(t *testing.T) { checkSealedFile(t, "kotlin_sealed.json") }

func TestGoSealedFixtures(t *testing.T) {
	if writing() {
		save(t, "go_sealed.json", buildGoSealed(t))
	}
	checkSealedFile(t, "go_sealed.json")
}

func checkSealedFile(t *testing.T, name string) {
	for _, v := range load[sealVector](t, name) {
		t.Run(v.Name, func(t *testing.T) {
			priv, err := PrivateKeyFromScalar(unhex(t, v.RecipientPriv))
			if err != nil {
				t.Fatal(err)
			}
			if got := hex.EncodeToString(EncodePublicKey(&priv.PublicKey)); got != v.RecipientPub {
				t.Fatalf("public key derivation mismatch %s vs %s", got, v.RecipientPub)
			}
			env := &commonv1.SealedEnvelope{EphemeralPublicKey: unhex(t, v.Ephemeral), WrappedKey: unhex(t, v.WrappedKey), Ciphertext: unhex(t, v.Ciphertext)}
			got, err := Unseal(priv, env)
			if v.ExpectOK {
				if err != nil || hex.EncodeToString(got) != v.Payload {
					t.Fatalf("unseal: %v got=%x want=%s", err, got, v.Payload)
				}
			} else if err == nil {
				t.Fatalf("unseal succeeded, want failure")
			}
		})
	}
}

func buildGoSealed(t *testing.T) []sealVector {
	recipient, other := fixedKey(t, 4), fixedKey(t, 5)
	var out []sealVector
	add := func(name string, payload []byte, env *commonv1.SealedEnvelope, who *ecdsa.PrivateKey, ok bool) {
		out = append(out, sealVector{Name: name, RecipientPriv: hex.EncodeToString(who.D.FillBytes(make([]byte, 32))), RecipientPub: hex.EncodeToString(EncodePublicKey(&who.PublicKey)),
			Payload: hex.EncodeToString(payload), Ephemeral: hex.EncodeToString(env.EphemeralPublicKey), WrappedKey: hex.EncodeToString(env.WrappedKey), Ciphertext: hex.EncodeToString(env.Ciphertext), ExpectOK: ok})
	}
	seal := func(p []byte) *commonv1.SealedEnvelope {
		e, err := Seal(&recipient.PublicKey, p)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	p := []byte("go sealed secret \xc3\xa9")
	e := seal(p)
	add("seal_short", p, e, recipient, true)
	add("seal_empty_payload", nil, seal(nil), recipient, true)
	big := make([]byte, 4096)
	for i := range big {
		big[i] = byte(i * 11)
	}
	add("seal_4k", big, seal(big), recipient, true)
	add("wrong_recipient", p, e, other, false)
	ct := append([]byte(nil), e.Ciphertext...)
	ct[14] ^= 1
	add("tampered_ciphertext", p, &commonv1.SealedEnvelope{EphemeralPublicKey: e.EphemeralPublicKey, WrappedKey: e.WrappedKey, Ciphertext: ct}, recipient, false)
	add("truncated_wrapped_key", p, &commonv1.SealedEnvelope{EphemeralPublicKey: e.EphemeralPublicKey, WrappedKey: e.WrappedKey[:10], Ciphertext: e.Ciphertext}, recipient, false)
	add("ephemeral_key_omitted", p, &commonv1.SealedEnvelope{WrappedKey: e.WrappedKey, Ciphertext: e.Ciphertext}, recipient, false)
	return out
}

func TestSignRoundTripAndTranscript(t *testing.T) {
	k := fixedKey(t, 7)
	sc, err := Sign(k, LabelMessage, []byte("hi"))
	if err != nil || !Verify(sc, LabelMessage, &k.PublicKey) || Verify(sc, LabelTyping, &k.PublicKey) {
		t.Fatal("round trip / label separation failed")
	}
	// 8-byte length-prefixed fields: label(8)=3, content "hi", empty previous signature.
	want := "0000000000000008" + "0000000000000003" + "0000000000000002" + "6869" + "0000000000000000"
	if got := hex.EncodeToString(Transcript(3, []byte("hi"), nil)); got != want {
		t.Fatalf("transcript %s want %s", got, want)
	}
}

type bigInt = big.Int

func itoa(l int64) string { return strconv.FormatInt(l, 10) }
