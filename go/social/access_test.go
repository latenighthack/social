package social_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"math/big"
	"slices"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/latenighthack/lockers/go/gen/common/v1"
	roomv1 "github.com/latenighthack/lockers/go/gen/room/v1"
	sessionv1 "github.com/latenighthack/lockers/go/gen/session/v1"
	"github.com/latenighthack/lockers/go/lockers"
	"github.com/latenighthack/lockers/go/lockerstest"
	"github.com/latenighthack/social/go/social"
	"github.com/latenighthack/social/go/socialtest"
)

func TestAccessPolicyMarksOnlyAccountRoomKeyspacesOwnerOnly(t *testing.T) {
	ownerOnly := []int32{1, 2, 8, 10, 40}
	for ks := int32(-1); ks <= 50; ks++ {
		want := lockers.AccessOpen
		if slices.Contains(ownerOnly, ks) {
			want = lockers.AccessOwnerOnly
		}
		// The room never matters: the policy is decided from the keyspace alone.
		for _, room := range [][]byte{nil, []byte("any room"), make([]byte, 34)} {
			if got := social.AccessPolicy(room, ks); got != want {
				t.Fatalf("keyspace %d room %x: got %v want %v", ks, room, got, want)
			}
		}
	}
}

// Over the wire on a Lockers host, with the policy installed either way a host can install it:
// strangers are denied the owner-only keyspaces (and don't see them in whole-room reads), the
// room's owner reads them with an attestation, and open keyspaces are unaffected.
func TestOwnerOnlyKeyspacesOverTheWire(t *testing.T) {
	t.Run("social.Extensions", func(t *testing.T) {
		exts, err := social.Extensions(context.Background(), social.Config{})
		if err != nil {
			t.Fatal(err)
		}
		var opts []lockerstest.Option
		for _, e := range exts {
			opts = append(opts, lockerstest.WithExtension(e))
		}
		runOwnerOnlyOverTheWire(t, lockerstest.Start(t, opts...))
	})
	t.Run("lockers.Config", func(t *testing.T) {
		runOwnerOnlyOverTheWire(t, lockerstest.Start(t, lockerstest.WithConfig(func(c *lockers.Config) {
			c.AccessPolicy = social.AccessPolicy
		})))
	})
}

var (
	ownerOnlyKeyspaces = []int64{1, 2, 8, 10, 40}
	openKeyspaces      = []int64{3, 4, 9, 41}
)

func runOwnerOnlyOverTheWire(t *testing.T, srv *lockerstest.Server) {
	ctx := context.Background()
	w := &wire{t: t, srv: srv, rpc: socialtest.NewClient(srv.URL)}
	room := randomBytes(32)

	// One locker per keyspace, written before the room is locked, then a TOFU ROOM lock by the
	// owner's account key (as the account room is locked to the account key).
	all := append(slices.Clone(ownerOnlyKeyspaces), openKeyspaces...)
	for _, ks := range all {
		w.call("PostLockerChange", &roomv1.PostLockerChangeRequest{RoomId: &commonv1.RoomId{RawValue: room},
			LockerId: lockerID(ks), Locker: &commonv1.Locker{Open: &commonv1.Locker_OpenLocker{EncodedPayload: []byte("body")}},
			WriteRequestId: randomBytes(16)}, &roomv1.PostLockerChangeResponse{})
	}
	accountKey := newKey(t)
	lock := &roomv1.LockLockerResponse{}
	w.call("LockLocker", &roomv1.LockLockerRequest{RoomId: &commonv1.RoomId{RawValue: room}, Grant: &commonv1.LockGrant{
		Scope:     &commonv1.LockScope{Kind: commonv1.LockScopeKind_LOCK_SCOPE_ROOM},
		PublicKey: &commonv1.Secp256R1Key_PublicKey{RawValue: accountKey.public()}}}, lock)
	if lock.Result != roomv1.LockLockerResponse_OK {
		t.Fatalf("lock: %v", lock.Result)
	}

	owner, stranger := w.session(ctx), w.session(ctx)
	strangerKey := newKey(t)

	for _, ks := range ownerOnlyKeyspaces {
		if code := w.getLocker(room, ks, stranger, nil); code != codes.PermissionDenied {
			t.Fatalf("stranger read of keyspace %d without attestation: %v", ks, code)
		}
		if code := w.getLocker(room, ks, stranger, &strangerKey); code != codes.PermissionDenied {
			t.Fatalf("stranger read of keyspace %d attested by its own key: %v", ks, code)
		}
		if code := w.snapshot(room, ks, stranger, &strangerKey); code != codes.PermissionDenied {
			t.Fatalf("stranger snapshot of keyspace %d: %v", ks, code)
		}
		if code := w.getLocker(room, ks, owner, &accountKey); code != codes.OK {
			t.Fatalf("owner read of keyspace %d: %v", ks, code)
		}
		if code := w.snapshot(room, ks, owner, &accountKey); code != codes.OK {
			t.Fatalf("owner snapshot of keyspace %d: %v", ks, code)
		}
	}
	for _, ks := range openKeyspaces {
		if code := w.getLocker(room, ks, stranger, nil); code != codes.OK {
			t.Fatalf("open keyspace %d: %v", ks, code)
		}
	}

	// Whole-room reads: strangers get the open keyspaces only, the owner gets everything.
	if got := w.getAll(room, stranger, nil); !slices.Equal(got, openKeyspaces) {
		t.Fatalf("stranger whole-room read: %v", got)
	}
	want := slices.Sorted(slices.Values(all))
	if got := w.getAll(room, owner, &accountKey); !slices.Equal(got, want) {
		t.Fatalf("owner whole-room read: %v", got)
	}
}

// --- a minimal Lockers wire client: sessions, session proofs and owner attestations ---

type wire struct {
	t   *testing.T
	srv *lockerstest.Server
	rpc *socialtest.Client
}

const roomService = "com.latenighthack.lockers.room.v1.Room/"

func (w *wire) call(method string, req, resp proto.Message) {
	w.t.Helper()
	if err := w.rpc.Call(context.Background(), roomService+method, req, resp); err != nil {
		w.t.Fatalf("%s: %v", method, err)
	}
}

type session struct {
	id  []byte
	key key
	rev int64 // the last subscription intent revision
}

// session creates a session over WatchSession and keeps its stream open for the test.
func (w *wire) session(ctx context.Context) *session {
	w.t.Helper()
	s := &session{id: randomBytes(16), key: newKey(w.t)}
	url := "ws" + strings.TrimPrefix(w.srv.URL, "http") + "/api/com.latenighthack.lockers.session.v1.Session/WatchSession"
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{Subprotocols: []string{"ktbuf.stream.v1"}})
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = conn.CloseNow() })
	create, _ := proto.Marshal(&sessionv1.WatchSessionRequest{Request: &sessionv1.WatchSessionRequest_Create_{
		Create: &sessionv1.WatchSessionRequest_Create{SessionId: &commonv1.SessionId{RawValue: s.id},
			PublicKey: &commonv1.Secp256R1Key_PublicKey{RawValue: s.key.public()}}}})
	if err := conn.Write(ctx, websocket.MessageBinary, create); err != nil {
		w.t.Fatal(err)
	}
	_, b, err := conn.Read(ctx)
	if err != nil {
		w.t.Fatal(err)
	}
	reply := &sessionv1.WatchSessionResponse{}
	if err := proto.Unmarshal(b, reply); err != nil || reply.GetOpen().GetResult() != sessionv1.WatchSessionResponse_Open_OK {
		w.t.Fatalf("create session: %v %v", reply, err)
	}
	return s
}

// prove sets session, attestation (by attest over scope, when non-nil) and a session proof bound
// to the same nonce, as the connector's RoomReadAuthority hook does.
func (w *wire) prove(op string, room []byte, scope int32, s *session, attest *key, req proto.Message,
	set func(*commonv1.SessionId, *commonv1.SessionProof, *commonv1.OwnerAttestation)) {
	nonce := randomBytes(32)
	sid := &commonv1.SessionId{RawValue: s.id}
	var att *commonv1.OwnerAttestation
	if attest != nil {
		pre := newPreimage("lockers/owner-read/v1").bytes(room)
		pre = binary.BigEndian.AppendUint32(pre, uint32(scope))
		att = &commonv1.OwnerAttestation{Signature: &commonv1.Signature{SigningVersion: 2,
			Signature: attest.sign(pre.bytes(s.id).bytes(nonce))}}
	}
	set(sid, nil, att)
	unsigned, err := proto.Marshal(req)
	if err != nil {
		w.t.Fatal(err)
	}
	digest := sha256.Sum256(unsigned)
	issued := w.srv.Clock.Now().UnixMilli()
	msg := newPreimage("lockers/v2/session/" + op).bytes(s.id).bytes(digest[:]).long(issued).bytes(nonce)
	set(sid, &commonv1.SessionProof{IssuedAtMs: issued, Nonce: nonce,
		Signature: &commonv1.Signature{SigningVersion: 2, Signature: s.key.sign(msg)}}, att)
}

func (w *wire) getLocker(room []byte, ks int64, s *session, attest *key) codes.Code {
	req := &roomv1.GetLockerRequest{RoomId: &commonv1.RoomId{RawValue: room}, LockerId: lockerID(ks)}
	w.prove("get-locker", room, int32(ks), s, attest, req, func(sid *commonv1.SessionId, p *commonv1.SessionProof, a *commonv1.OwnerAttestation) {
		req.SessionId, req.Proof, req.OwnerAttestation = sid, p, a
	})
	resp := &roomv1.GetLockerResponse{}
	err := w.rpc.Call(context.Background(), roomService+"GetLocker", req, resp)
	if err == nil && resp.GetLocker() == nil {
		w.t.Fatalf("keyspace %d: no locker", ks)
	}
	return socialtest.CodeOf(err)
}

func (w *wire) snapshot(room []byte, ks int64, s *session, attest *key) codes.Code {
	req := &roomv1.SubscribeAndSnapshotRequest{RoomId: &commonv1.RoomId{RawValue: room}, SessionId: &commonv1.SessionId{RawValue: s.id},
		Keyspaces: []*commonv1.LockerKeyspace{{Value: ks}}}
	s.rev++
	req.IntentRevision = s.rev
	w.prove("subscribe-and-snapshot", room, int32(ks), s, attest, req, func(_ *commonv1.SessionId, p *commonv1.SessionProof, a *commonv1.OwnerAttestation) {
		req.Proof, req.OwnerAttestation = p, a
	})
	resp := &roomv1.SubscribeAndSnapshotResponse{}
	err := w.rpc.Call(context.Background(), roomService+"SubscribeAndSnapshot", req, resp)
	if err == nil && (resp.Result != roomv1.SubscriptionResponse_OK || len(resp.Lockers) != 1) {
		w.t.Fatalf("keyspace %d snapshot: %v, %d lockers", ks, resp.Result, len(resp.Lockers))
	}
	return socialtest.CodeOf(err)
}

// getAll is a whole-room GetAllLockers; it returns the keyspaces of the lockers it sees, sorted.
func (w *wire) getAll(room []byte, s *session, attest *key) []int64 {
	w.t.Helper()
	req := &roomv1.GetAllLockersRequest{RoomId: &commonv1.RoomId{RawValue: room}}
	if attest != nil {
		w.prove("get-all-lockers", room, -1<<31, s, attest, req, func(sid *commonv1.SessionId, p *commonv1.SessionProof, a *commonv1.OwnerAttestation) {
			req.SessionId, req.Proof, req.OwnerAttestation = sid, p, a
		})
	}
	resp := &roomv1.GetAllLockersResponse{}
	w.call("GetAllLockers", req, resp)
	var out []int64
	for _, l := range resp.Lockers {
		if l.GetLocker() != nil {
			out = append(out, l.GetLockerId().GetKeyspace().GetValue())
		}
	}
	slices.Sort(out)
	return out
}

func lockerID(ks int64) *commonv1.LockerId {
	return &commonv1.LockerId{RawValue: []byte("locker"), Keyspace: &commonv1.LockerKeyspace{Value: ks}}
}

// preimage is the Lockers signing preimage: 8-byte big-endian lengths and longs.
type preimage []byte

func newPreimage(domain string) preimage { return preimage(nil).bytes([]byte(domain)) }

func (p preimage) long(v int64) preimage   { return binary.BigEndian.AppendUint64(p, uint64(v)) }
func (p preimage) bytes(v []byte) preimage { return append(p.long(int64(len(v))), v...) }

type key struct{ priv *ecdsa.PrivateKey }

func newKey(t *testing.T) key {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key{k}
}

func (k key) public() []byte { return elliptic.MarshalCompressed(elliptic.P256(), k.priv.X, k.priv.Y) }

// sign is raw r‖s P-256 over SHA-256(msg), normalised to low-S: Go's ecdsa.Sign does not
// normalise s and the Lockers Go server rejects high-S signatures.
func (k key) sign(msg []byte) []byte {
	d := sha256.Sum256(msg)
	r, s, err := ecdsa.Sign(rand.Reader, k.priv, d[:])
	if err != nil {
		panic(err)
	}
	n := elliptic.P256().Params().N
	if s.Cmp(new(big.Int).Rsh(n, 1)) > 0 {
		s = new(big.Int).Sub(n, s)
	}
	out := make([]byte, 64)
	r.FillBytes(out[:32])
	s.FillBytes(out[32:])
	return out
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}
