package rooms

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	commonv1 "github.com/latenighthack/social/go/gen/common/v1"
	roomsv1 "github.com/latenighthack/social/go/gen/rooms/v1"
	"google.golang.org/protobuf/proto"
)

// Golden vectors shared with the Kotlin side (GoParityVectorsTest). kotlin_vectors.json is made by
// Kotlin and must open here; go_vectors.json is made here (ROOMS_WRITE_VECTORS=true) and must open
// in Kotlin.

type vectors map[string]string

func loadVectors(t *testing.T, name string) vectors {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	v := vectors{}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func (v vectors) b(t *testing.T, k string) []byte {
	t.Helper()
	s, ok := v[k]
	if !ok {
		t.Fatalf("missing vector %q", k)
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("%s: %v", k, err)
	}
	return b
}

func (v vectors) i(t *testing.T, k string) int64 {
	t.Helper()
	n, err := strconv.ParseInt(v[k], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestKotlinVectorsOpenInGo(t *testing.T) {
	v := loadVectors(t, "kotlin_vectors.json")

	// Room id derivation and the key/room check agree with Kotlin's RoomKeying.
	gpriv, err := privateKeyFromRaw(v.b(t, "group_private_key"))
	if err != nil {
		t.Fatal(err)
	}
	if got := compress(gpriv.PublicKey()); hex.EncodeToString(got) != v["group_public_key"] {
		t.Fatalf("public key %x != %s", got, v["group_public_key"])
	}
	if !keyMatchesRoom(v.b(t, "group_private_key"), v.b(t, "room_id")) {
		t.Fatal("kotlin room id does not match kotlin group key")
	}

	// A Kotlin-sealed envelope opens with the recipient key and carries the Kotlin Invite.
	env := &commonv1.SealedEnvelope{EphemeralPublicKey: v.b(t, "sealed_ephemeral_public_key"), WrappedKey: v.b(t, "sealed_wrapped_key"), Ciphertext: v.b(t, "sealed_ciphertext")}
	payload, err := unseal(v.b(t, "recipient_private_key"), env)
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(payload) != v["payload"] {
		t.Fatal("payload mismatch")
	}
	invite := &roomsv1.Invite{}
	if err := proto.Unmarshal(payload, invite); err != nil {
		t.Fatal(err)
	}
	if invite.Kind != roomsv1.RoomKind_ROOM_KIND_GROUP || hex.EncodeToString(invite.RoomId) != v["room_id"] || hex.EncodeToString(invite.GroupPrivateKey) != v["group_private_key"] {
		t.Fatalf("invite %v", invite)
	}

	// Kotlin-encrypted records decrypt, with both remaining-use levels.
	master, code := v.b(t, "master_key"), v.b(t, "code")
	id := lookupKey(code)
	if hex.EncodeToString(id) != v["lookup_key"] {
		t.Fatal("lookup key mismatch")
	}
	for field, remaining := range map[string]int64{"record_fresh": 3, "record_after_one_use": 2} {
		s, err := decryptSecret(master, id, v.b(t, field))
		if err != nil {
			t.Fatalf("%s: %v", field, err)
		}
		if hex.EncodeToString(s.RoomId) != v["room_id"] || hex.EncodeToString(s.GroupPrivateKey) != v["group_private_key"] ||
			hex.EncodeToString(s.AllowedProfileId) != v["allowed_profile_id"] || s.ExpiryMillis != v.i(t, "expiry_millis") ||
			s.MaxUses != v.i(t, "max_uses") || s.RemainingUses != remaining {
			t.Fatalf("%s: %v", field, s)
		}
	}
	// AAD binds the lookup key; a wrong master key fails.
	if _, err := decryptSecret(master, lookupKey([]byte("other")), v.b(t, "record_fresh")); err == nil {
		t.Fatal("record opened under the wrong lookup key")
	}
	if _, err := decryptSecret(make([]byte, 32), id, v.b(t, "record_fresh")); err == nil {
		t.Fatal("record opened under the wrong master key")
	}
}

func TestGoVectorsForKotlin(t *testing.T) {
	path := filepath.Join("testdata", "go_vectors.json")
	if os.Getenv("ROOMS_WRITE_VECTORS") == "true" {
		group, _ := ecdh.P256().GenerateKey(rand.Reader)
		roomID := append(compress(group.PublicKey()), publicKeyedMarker)
		recipient, _ := ecdh.P256().GenerateKey(rand.Reader)
		allowed, _ := ecdh.P256().GenerateKey(rand.Reader)
		payload, _ := proto.Marshal(&roomsv1.Invite{Kind: roomsv1.RoomKind_ROOM_KIND_GROUP, RoomId: roomID, GroupPrivateKey: group.Bytes()})
		env, err := seal(compress(recipient.PublicKey()), payload)
		if err != nil {
			t.Fatal(err)
		}
		master := make([]byte, 32)
		code := make([]byte, 32)
		rand.Read(master)
		rand.Read(code)
		id := lookupKey(code)
		secret := &roomsv1.InviteCodeSecret{RoomId: roomID, GroupPrivateKey: group.Bytes(), ExpiryMillis: 4102444800000, MaxUses: 3, AllowedProfileId: compress(allowed.PublicKey()), RemainingUses: 3}
		fresh, err := encryptSecret(master, id, secret)
		if err != nil {
			t.Fatal(err)
		}
		secret.RemainingUses = 2
		used, err := encryptSecret(master, id, secret)
		if err != nil {
			t.Fatal(err)
		}
		h := hex.EncodeToString
		out, _ := json.MarshalIndent(vectors{
			"group_private_key": h(group.Bytes()), "room_id": h(roomID),
			"recipient_private_key": h(recipient.Bytes()), "payload": h(payload),
			"sealed_ephemeral_public_key": h(env.EphemeralPublicKey), "sealed_wrapped_key": h(env.WrappedKey), "sealed_ciphertext": h(env.Ciphertext),
			"master_key": h(master), "code": h(code), "lookup_key": h(id),
			"expiry_millis": "4102444800000", "max_uses": "3", "allowed_profile_id": h(secret.AllowedProfileId),
			"record_fresh": h(fresh), "record_after_one_use": h(used),
		}, "", "  ")
		if err := os.WriteFile(path, append(out, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The committed file must still open in Go too.
	v := loadVectors(t, "go_vectors.json")
	env := &commonv1.SealedEnvelope{EphemeralPublicKey: v.b(t, "sealed_ephemeral_public_key"), WrappedKey: v.b(t, "sealed_wrapped_key"), Ciphertext: v.b(t, "sealed_ciphertext")}
	payload, err := unseal(v.b(t, "recipient_private_key"), env)
	if err != nil || hex.EncodeToString(payload) != v["payload"] {
		t.Fatalf("go vector does not open: %v", err)
	}
	if _, err := decryptSecret(v.b(t, "master_key"), v.b(t, "lookup_key"), v.b(t, "record_fresh")); err != nil {
		t.Fatal(err)
	}
}

func TestSealOpensOnlyForRecipient(t *testing.T) {
	r1, _ := ecdh.P256().GenerateKey(rand.Reader)
	r2, _ := ecdh.P256().GenerateKey(rand.Reader)
	env, err := seal(compress(r1.PublicKey()), []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := unseal(r1.Bytes(), env); err != nil || string(got) != "hello" {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := unseal(r2.Bytes(), env); err == nil {
		t.Fatal("other key opened the envelope")
	}
	// Uncompressed recipient keys are accepted as in Kotlin's decodePoint.
	if _, err := seal(r1.PublicKey().Bytes(), nil); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{nil, {}, {2}, make([]byte, 33), append([]byte{5}, make([]byte, 32)...)} {
		if _, err := seal(bad, []byte("x")); err == nil {
			t.Fatalf("seal accepted %x", bad)
		}
	}
}

func TestKeyMatchesRoomRejectsBadKeys(t *testing.T) {
	g, _ := ecdh.P256().GenerateKey(rand.Reader)
	room := append(compress(g.PublicKey()), publicKeyedMarker)
	if !keyMatchesRoom(g.Bytes(), room) {
		t.Fatal("own key rejected")
	}
	for _, bad := range [][]byte{nil, make([]byte, 32), make([]byte, 31), append(g.Bytes(), 0)} {
		if keyMatchesRoom(bad, room) {
			t.Fatalf("accepted %x", bad)
		}
	}
	if keyMatchesRoom(g.Bytes(), compress(g.PublicKey())) {
		t.Fatal("room id without marker accepted")
	}
}
