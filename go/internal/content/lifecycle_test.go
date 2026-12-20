package content_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"crypto"
	"github.com/latenighthack/lockers/go/lockers"
	"github.com/latenighthack/lockers/go/lockerstest"
	remotecontentv1 "github.com/latenighthack/social/go/gen/remotecontent/v1"
	"github.com/latenighthack/social/go/internal/content"
	"google.golang.org/grpc/codes"
)

func forEachFlow(t *testing.T, fn func(t *testing.T, f flow)) {
	for _, f := range flows {
		t.Run(f.name, func(t *testing.T) { fn(t, f) })
	}
}

var png = []byte("\x89PNG\r\n\x1a\n-pretend-ciphertext-")

func TestReserveUploadFinalizeGet(t *testing.T) {
	forEachFlow(t, func(t *testing.T, f flow) {
		e := newEnv(t, f)
		r := e.reserve(png, true)
		if r.AssetId == "" || r.Upload.MaxBytes != int64(len(png)) || r.Upload.ExpiresAtMillis != e.srv.Clock.Now().Add(10*time.Minute).UnixMilli() {
			t.Fatalf("reserve response: %v", r)
		}

		// Pending assets are not resolvable and not downloadable.
		if _, c := e.resolve(r.AssetId); c != codes.NotFound {
			t.Fatalf("pending resolve: %v", c)
		}
		if s, _, _ := e.do("GET", content.AssetPath(r.AssetId, "original"), nil); s != 404 {
			t.Fatalf("pending GET: %d", s)
		}
		// Finalize before the bytes arrive is a retryable precondition failure.
		if _, c := e.finalize(r.AssetId, nil); c != codes.FailedPrecondition {
			t.Fatalf("finalize without upload: %v", c)
		}

		if s := e.upload(r, png); s != 200 {
			t.Fatalf("upload: %d", s)
		}
		// The upload capability is not a download capability.
		if s, _, _ := e.do("GET", r.Upload.Url, nil); s == 200 && f.presigned == false {
			t.Fatal("upload URL must not serve bytes before finalize")
		}
		fin, c := e.finalize(r.AssetId, nil)
		if c != codes.OK || fin.SizeBytes != int64(len(png)) || !bytes.Equal(fin.Sha256, sum(png)) {
			t.Fatalf("finalize: %v %v", c, fin)
		}
		res, c := e.resolve(r.AssetId)
		if c != codes.OK || res.MimeType != "image/png" || res.SizeBytes != int64(len(png)) {
			t.Fatalf("resolve: %v %v", c, res)
		}
		if res.Url != content.AssetPath(r.AssetId, "original") {
			t.Fatalf("app delivery must be the stable application URL, got %q", res.Url)
		}
		s, body, h := e.do("GET", res.Url, nil)
		if s != 200 || !bytes.Equal(body, png) || h.Get("Content-Type") != "image/png" || h.Get("X-Content-Type-Options") != "nosniff" ||
			h.Get("Cache-Control") != "public, max-age=31536000, immutable" {
			t.Fatalf("GET %d %v", s, h)
		}
		// The staging object is gone after promotion and the object paths are anonymous.
		for _, k := range e.keys() {
			if !regexp.MustCompile(`^(staging|blobs)/[0-9a-f]{32}$`).MatchString(k) || strings.Contains(k, r.AssetId) {
				t.Fatalf("object key %q must be random and unrelated to the asset id", k)
			}
			if strings.HasPrefix(k, "staging/") {
				t.Fatalf("staging object %q survived finalize", k)
			}
		}
	})
}

func TestFinalizeIsIdempotent(t *testing.T) {
	forEachFlow(t, func(t *testing.T, f flow) {
		e := newEnv(t, f)
		r := e.reserve(png, true)
		e.upload(r, png)
		a, c1 := e.finalize(r.AssetId, nil)
		b, c2 := e.finalize(r.AssetId, nil)
		d, c3 := e.finalize(r.AssetId, sum(png))
		if c1 != codes.OK || c2 != codes.OK || c3 != codes.OK || a.SizeBytes != b.SizeBytes || !bytes.Equal(a.Sha256, d.Sha256) {
			t.Fatalf("finalize x3: %v %v %v", c1, c2, c3)
		}
		if _, c := e.finalize(r.AssetId, sum([]byte("other"))); c != codes.FailedPrecondition {
			t.Fatalf("finalize with other digest after acceptance: %v", c)
		}
	})
}

func TestOverwriteAfterFinalizeCannotChangeAcceptedBytes(t *testing.T) {
	forEachFlow(t, func(t *testing.T, f flow) {
		e := newEnv(t, f)
		r := e.reserve(png, true)
		e.upload(r, png)
		e.finalize(r.AssetId, nil)
		evil := bytes.Repeat([]byte{'X'}, len(png))
		// The upload URL is still within its validity window. Local issuers refuse; presigned
		// URLs may still write the staging key, but never the promoted object.
		s := e.upload(r, evil)
		if !f.presigned && s != 409 {
			t.Fatalf("local overwrite: %d", s)
		}
		_, body, _ := e.do("GET", content.AssetPath(r.AssetId, "original"), nil)
		if !bytes.Equal(body, png) {
			t.Fatalf("accepted bytes changed: %q", body)
		}
		if _, c := e.finalize(r.AssetId, nil); c != codes.OK {
			t.Fatalf("finalize after overwrite attempt: %v", c)
		}
		_, body, _ = e.do("GET", content.AssetPath(r.AssetId, "original"), nil)
		if !bytes.Equal(body, png) {
			t.Fatal("accepted bytes changed after re-finalize")
		}
	})
}

func TestSizeAndDigestMismatch(t *testing.T) {
	forEachFlow(t, func(t *testing.T, f flow) {
		e := newEnv(t, f)
		r := e.reserve(png, true)
		// Same length, different bytes: digest mismatch, reservation stays open.
		if s := e.upload(r, bytes.Repeat([]byte{'Z'}, len(png))); s != 200 {
			t.Fatalf("upload: %d", s)
		}
		if _, c := e.finalize(r.AssetId, nil); c != codes.InvalidArgument {
			t.Fatalf("digest mismatch: %v", c)
		}
		if _, c := e.resolve(r.AssetId); c != codes.NotFound {
			t.Fatal("mismatched asset must stay pending")
		}
		// Wrong size.
		short := png[:len(png)-3]
		s := e.upload(r, short)
		if !f.presigned {
			if s != 400 {
				t.Fatalf("short local upload: %d", s)
			}
		} else {
			// The object store enforces the signed Content-Length; the fake does not, so verify
			// that finalize still refuses the size.
			if _, c := e.finalize(r.AssetId, nil); c != codes.InvalidArgument {
				t.Fatalf("size mismatch: %v", c)
			}
		}
		if s := e.upload(r, append(png, 'x')); s != 413 && !f.presigned {
			t.Fatalf("oversize local upload: %d", s)
		}
		// Correct bytes can still be uploaded and finalized before the deadline.
		if s := e.upload(r, png); s != 200 {
			t.Fatalf("re-upload: %d", s)
		}
		if _, c := e.finalize(r.AssetId, nil); c != codes.OK {
			t.Fatalf("finalize after fixing: %v", c)
		}
	})
}

func TestDigestBinding(t *testing.T) {
	e := newEnv(t, flows[0])
	// Bound at finalize rather than reserve.
	r := e.reserve(png, false)
	e.upload(r, png)
	if _, c := e.finalize(r.AssetId, nil); c != codes.InvalidArgument {
		t.Fatalf("no digest anywhere: %v", c)
	}
	if _, c := e.finalize(r.AssetId, []byte("short")); c != codes.InvalidArgument {
		t.Fatalf("malformed digest: %v", c)
	}
	if _, c := e.finalize(r.AssetId, sum(png)); c != codes.OK {
		t.Fatalf("digest at finalize: %v", c)
	}
	// Conflicting digests at reserve and finalize.
	r = e.reserve(png, true)
	e.upload(r, png)
	if _, c := e.finalize(r.AssetId, sum([]byte("different"))); c != codes.InvalidArgument {
		t.Fatalf("conflicting digests: %v", c)
	}
}

func TestReserveValidation(t *testing.T) {
	e := newEnv(t, flows[0])
	c := commit(newSecret())
	cases := map[string]*remotecontentv1.ReserveAssetRequest{
		"unknown class":     {MediaClass: "nope", SizeBytes: 1, UploadCommitment: c},
		"zero size":         {SizeBytes: 0, UploadCommitment: c},
		"too big":           {SizeBytes: content.MaxObjectBytes + 1, UploadCommitment: c},
		"bad variant":       {Variant: "../x", SizeBytes: 1, UploadCommitment: c},
		"bad digest":        {SizeBytes: 1, Sha256: []byte{1}, UploadCommitment: c},
		"bad mime":          {SizeBytes: 1, MimeType: "a\nb", UploadCommitment: c},
		"foreign asset":     {SizeBytes: 1, AssetId: "does-not-exist", UploadSecret: newSecret()},
		"no commitment":     {SizeBytes: 1},
		"short commitment":  {SizeBytes: 1, UploadCommitment: c[:16]},
		"secret, new asset": {SizeBytes: 1, UploadSecret: newSecret()},
	}
	for name, req := range cases {
		if c := e.rpc(assetsSvc+"ReserveAsset", req, nil); c == codes.OK {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestVariantsOfOneAsset(t *testing.T) {
	e := newEnv(t, flows[1])
	thumb := []byte("thumb")
	secret := newSecret()
	var a remotecontentv1.ReserveAssetResponse
	e.rpc(assetsSvc+"ReserveAsset", &remotecontentv1.ReserveAssetRequest{Variant: "original", SizeBytes: int64(len(png)), Sha256: sum(png), UploadCommitment: commit(secret)}, &a)
	var b remotecontentv1.ReserveAssetResponse
	if c := e.rpc(assetsSvc+"ReserveAsset", &remotecontentv1.ReserveAssetRequest{AssetId: a.AssetId, Variant: "thumb", SizeBytes: int64(len(thumb)), Sha256: sum(thumb), UploadSecret: secret}, &b); c != codes.OK || b.AssetId != a.AssetId {
		t.Fatalf("second variant: %v", c)
	}
	if c := e.rpc(assetsSvc+"ReserveAsset", &remotecontentv1.ReserveAssetRequest{AssetId: a.AssetId, Variant: "thumb", SizeBytes: 1, UploadSecret: secret}, nil); c != codes.AlreadyExists {
		t.Fatalf("duplicate variant: %v", c)
	}
	e.upload(&a, png)
	e.upload(&b, thumb)
	for _, v := range []string{"original", "thumb"} {
		if _, c := e.finalizeWith(a.AssetId, v, nil, secret); c != codes.OK {
			t.Fatalf("finalize %s: %v", v, c)
		}
	}
	if _, body, _ := e.do("GET", content.AssetPath(a.AssetId, "thumb"), nil); string(body) != "thumb" {
		t.Fatalf("thumb: %q", body)
	}
}

// --- upload pseudonym: the per-asset secret, never the account ---

func TestUploadSecretScopesFinalizeAndVariants(t *testing.T) {
	forEachStorage(t, func(t *testing.T, storage []lockerstest.Option) {
		e := newEnvOn(t, flows[0], storage)
		r := e.reserve(png, true)
		secret := e.secrets[r.AssetId]
		e.upload(r, png)

		// The answer for an asset that does not exist; every proof failure must match it exactly.
		code, notFound := e.call(assetsSvc+"FinalizeAsset", &remotecontentv1.FinalizeAssetRequest{AssetId: "does-not-exist", Variant: "original", UploadSecret: secret}, nil)
		if code != codes.NotFound {
			t.Fatalf("unknown asset: %v", code)
		}
		wrong := map[string][]byte{
			"missing":        nil,
			"wrong":          newSecret(),
			"short":          secret[:16],
			"the commitment": commit(secret),
		}
		expectNotFound := func(what string, c codes.Code, msg string) {
			t.Helper()
			if c != codes.NotFound || msg != notFound {
				t.Fatalf("%s: got %v %q, want exactly the unknown-asset answer %q", what, c, msg, notFound)
			}
		}
		check := func(phase string) {
			t.Helper()
			for name, s := range wrong {
				c, msg := e.call(assetsSvc+"FinalizeAsset", &remotecontentv1.FinalizeAssetRequest{AssetId: r.AssetId, Variant: "original", UploadSecret: s}, nil)
				expectNotFound(phase+" finalize, "+name+" secret", c, msg)
				// Extending the asset with a further variant, including one that already exists.
				for _, v := range []string{"thumb", "original"} {
					c, msg = e.call(assetsSvc+"ReserveAsset", &remotecontentv1.ReserveAssetRequest{AssetId: r.AssetId, Variant: v, SizeBytes: 1, UploadSecret: s}, nil)
					expectNotFound(phase+" add variant "+v+", "+name+" secret", c, msg)
				}
			}
		}
		check("pending")
		// The right secret: finalize, then extend the asset with a variant.
		if _, c := e.finalize(r.AssetId, nil); c != codes.OK {
			t.Fatalf("finalize with the secret: %v", c)
		}
		check("ready")
		var thumb remotecontentv1.ReserveAssetResponse
		if c := e.rpc(assetsSvc+"ReserveAsset", &remotecontentv1.ReserveAssetRequest{AssetId: r.AssetId, Variant: "thumb", SizeBytes: 5, Sha256: sum([]byte("thumb")), UploadSecret: secret}, &thumb); c != codes.OK || thumb.AssetId != r.AssetId {
			t.Fatalf("add variant with the secret: %v", c)
		}
		e.upload(&thumb, []byte("thumb"))
		if _, c := e.finalizeWith(r.AssetId, "thumb", nil, newSecret()); c != codes.NotFound {
			t.Fatalf("finalize a further variant with a wrong secret: %v", c)
		}
		if _, c := e.finalizeWith(r.AssetId, "thumb", nil, secret); c != codes.OK {
			t.Fatalf("finalize a further variant with the secret: %v", c)
		}
		if _, c := e.finalize(r.AssetId, nil); c != codes.OK {
			t.Fatalf("duplicate finalize with the secret: %v", c)
		}
		// Another asset's secret proves nothing about this one.
		other := e.reserve([]byte("other"), true)
		if _, c := e.finalizeWith(r.AssetId, "original", nil, e.secrets[other.AssetId]); c != codes.NotFound {
			t.Fatalf("finalize with another asset's secret: %v", c)
		}
		// The download side is opaque-locator based and needs no secret.
		if _, c := e.resolve(r.AssetId); c != codes.OK {
			t.Fatalf("resolve: %v", c)
		}
	})
}

func TestRowsNameNoAccount(t *testing.T) {
	forEachStorage(t, func(t *testing.T, storage []lockerstest.Option) {
		e := newEnvOn(t, flows[0], storage)
		a := e.reserve(png, true)
		e.upload(a, png)
		if _, c := e.finalize(a.AssetId, nil); c != codes.OK {
			t.Fatal(c)
		}
		if c := e.rpc(assetsSvc+"ReserveAsset", &remotecontentv1.ReserveAssetRequest{AssetId: a.AssetId, Variant: "thumb", SizeBytes: 1, UploadSecret: e.secrets[a.AssetId]}, nil); c != codes.OK {
			t.Fatal(c)
		}
		b := e.reserve([]byte("second asset, same client"), true)
		legacy := e.create("image/png")
		e.do("PUT", legacy.UploadUrl, png)

		rows, err := content.Rows(context.Background(), e.ext)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 4 {
			t.Fatalf("rows: %d", len(rows))
		}
		// Exactly these columns: none names, or could hold, an account or caller identity.
		want := []string{"asset_id", "binding", "class", "created_at", "declared_size", "expected_sha256", "expires_at",
			"final_key", "kind", "mime_type", "object_version", "sha256", "size", "staging_key", "state", "token_hash",
			"upload_commitment", "variant"}
		var got []string
		for col := range rows[0] {
			got = append(got, col)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("content_objects columns %v, want %v", got, want)
		}
		commitments := map[string]string{}
		for _, row := range rows {
			if row["kind"] == "legacy" {
				if row["upload_commitment"] != "" {
					t.Fatalf("legacy row has a commitment: %v", row)
				}
				continue
			}
			secret := e.secrets[row["asset_id"]]
			if want := fmt.Sprintf("%x", commit(secret)); row["upload_commitment"] != want {
				t.Fatalf("asset %s variant %s stores commitment %q, want %q", row["asset_id"], row["variant"], row["upload_commitment"], want)
			}
			for col, v := range row {
				if strings.Contains(v, fmt.Sprintf("%x", secret)) || strings.Contains(v, string(secret)) {
					t.Fatalf("column %s stores the upload secret", col)
				}
			}
			commitments[row["asset_id"]] = row["upload_commitment"]
		}
		// Two assets from one client share nothing that links them.
		if len(commitments) != 2 || commitments[a.AssetId] == commitments[b.AssetId] {
			t.Fatalf("assets from one client are linkable by commitment: %v", commitments)
		}
	})
}

func TestInterruptedLocalUpload(t *testing.T) {
	e := newEnv(t, flows[1])
	r := e.reserve(png, true)
	conn, err := net.Dial("tcp", strings.TrimPrefix(e.srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "PUT %s HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n%s", r.Upload.Url, len(png), png[:5])
	conn.Close()
	time.Sleep(50 * time.Millisecond)
	if _, c := e.finalize(r.AssetId, nil); c != codes.FailedPrecondition {
		t.Fatalf("finalize after interrupted upload: %v", c)
	}
	if s := e.upload(r, png); s != 200 {
		t.Fatalf("resume: %d", s)
	}
	if _, c := e.finalize(r.AssetId, nil); c != codes.OK {
		t.Fatalf("finalize after resume: %v", c)
	}
}

// --- expiry ---

func TestExpiredReservationIsSweptByOneShotDeadline(t *testing.T) {
	forEachFlow(t, func(t *testing.T, f flow) {
		e := newEnv(t, f)
		if e.srv.Clock.Pending() != 0 {
			t.Fatalf("an idle host must have no timers, has %d", e.srv.Clock.Pending())
		}
		r := e.reserve(png, true)
		e.upload(r, png) // abandoned: never finalized
		if e.srv.Clock.Pending() != 1 {
			t.Fatalf("one reservation arms exactly one one-shot deadline, got %d", e.srv.Clock.Pending())
		}
		// Past the deadline but inside the grace period: refused lazily, not yet swept.
		e.srv.Clock.Advance(10*time.Minute + time.Second)
		if _, c := e.finalize(r.AssetId, nil); c != codes.FailedPrecondition {
			t.Fatalf("expired finalize: %v", c)
		}
		if f.presigned == false {
			if s := e.upload(r, png); s != 403 {
				t.Fatalf("expired local upload: %d", s)
			}
		}
		e.srv.Clock.Advance(content.CleanupGrace)
		eventually(t, "sweep", func() bool {
			_, c := e.finalize(r.AssetId, nil)
			return c == codes.NotFound
		})
		eventually(t, "idle", func() bool { return e.srv.Clock.Pending() == 0 })
		if m, ok := e.store.(*content.MemoryStore); ok && len(m.Keys()) != 0 {
			t.Fatalf("expired objects were not deleted: %v", m.Keys())
		}
		if _, err := e.store.Stat(context.Background(), "staging/none", ""); !errors.Is(err, content.ErrNotFound) {
			t.Fatal(err)
		}
	})
}

func TestFinalizedAssetSurvivesItsOwnDeadline(t *testing.T) {
	forEachFlow(t, func(t *testing.T, f flow) {
		e := newEnv(t, f)
		r := e.reserve(png, true)
		e.upload(r, png)
		e.finalize(r.AssetId, nil)
		e.srv.Clock.Advance(time.Hour)
		eventually(t, "idle", func() bool { return e.srv.Clock.Pending() == 0 })
		if _, c := e.resolve(r.AssetId); c != codes.OK {
			t.Fatalf("resolve after deadline: %v", c)
		}
		if _, body, _ := e.do("GET", content.AssetPath(r.AssetId, "original"), nil); !bytes.Equal(body, png) {
			t.Fatal("bytes lost at the reservation deadline")
		}
	})
}

// crashStore completes promotion and then fails, as a process that died right after the copy.
type crashStore struct {
	content.BlobStore
	crash   atomic.Bool
	mu      sync.Mutex
	staging []string
}

func (c *crashStore) Put(ctx context.Context, key string, body io.Reader, o content.PutOptions) (content.ObjectInfo, error) {
	c.mu.Lock()
	c.staging = append(c.staging, key)
	c.mu.Unlock()
	return c.BlobStore.Put(ctx, key, body, o)
}

func (c *crashStore) stagingCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, k := range c.staging {
		if _, err := c.BlobStore.Stat(context.Background(), k, ""); err == nil {
			n++
		}
	}
	return n
}

func (c *crashStore) Finalize(ctx context.Context, req content.FinalizeRequest) (content.ObjectInfo, error) {
	info, err := c.BlobStore.Finalize(ctx, req)
	if err == nil && c.crash.Load() {
		return content.ObjectInfo{}, errors.New("simulated crash after promotion")
	}
	return info, err
}

func TestCrashAfterPromotionIsReconciledNotDeleted(t *testing.T) {
	forEachFlow(t, func(t *testing.T, f flow) {
		inner, s3srv := f.newStore(t)
		store := &crashStore{BlobStore: inner}
		store.crash.Store(true)
		e := newEnvWith(t, f, store, s3srv)
		r := e.reserve(png, true)
		e.upload(r, png)
		if _, c := e.finalize(r.AssetId, nil); c != codes.Internal {
			t.Fatalf("crashed finalize: %v", c)
		}
		if _, c := e.resolve(r.AssetId); c != codes.NotFound {
			t.Fatal("a half-finalized asset must not resolve")
		}
		// Nobody retries. The deadline sweep must complete the accepted object, not delete it.
		e.srv.Clock.Advance(10*time.Minute + content.CleanupGrace)
		eventually(t, "reconcile", func() bool { _, c := e.resolve(r.AssetId); return c == codes.OK })
		eventually(t, "idle", func() bool { return e.srv.Clock.Pending() == 0 })
		if _, body, _ := e.do("GET", content.AssetPath(r.AssetId, "original"), nil); !bytes.Equal(body, png) {
			t.Fatalf("reconciled bytes differ: %q", body)
		}
		eventually(t, "staging cleanup", func() bool {
			return store.stagingCount() == 0
		})
	})
}

func TestCrashAfterPromotionRetryCompletes(t *testing.T) {
	inner := content.NewMemoryStore()
	store := &crashStore{BlobStore: inner}
	store.crash.Store(true)
	e := newEnvWith(t, flows[0], store, nil)
	r := e.reserve(png, true)
	e.upload(r, png)
	e.finalize(r.AssetId, nil)
	store.crash.Store(false)
	if _, c := e.finalize(r.AssetId, nil); c != codes.OK {
		t.Fatalf("retry: %v", c)
	}
	if _, c := e.resolve(r.AssetId); c != codes.OK {
		t.Fatalf("resolve: %v", c)
	}
	if store.stagingCount() != 0 {
		t.Fatal("staging not cleaned")
	}
}

// --- recorded bindings ---

func TestRecordedBindingSurvivesDefaultWriterChange(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "content.sqlite")
	oldStore, err := content.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	newStore := content.NewMemoryStore()
	build := func(writer string) (*content.Extension, error) {
		return content.New(content.Options{
			Bindings: map[string]content.Binding{
				"old": {Store: oldStore, Delivery: content.AppDelivery{}},
				"new": {Store: newStore, Delivery: content.BaseURLDelivery{BaseURL: "https://cdn.example.com", PathPrefix: "m/"}},
			},
			Classes:      map[string]content.Class{"media": {Writer: writer, Issuer: content.LocalIssuer{}}},
			DefaultClass: "media",
			Legacy:       content.LegacyOptions{Writer: "old"},
		})
	}
	start := func(ext *content.Extension) *env {
		srv := lockerstest.Start(t, lockerstest.WithExtension(ext), lockerstest.WithConfig(func(c *lockers.Config) {
			c.Storage, c.DSN = lockers.StorageSQLite, dsn
		}))
		return &env{t: t, srv: srv, ext: ext}
	}
	ext1, err := build("old")
	if err != nil {
		t.Fatal(err)
	}
	e1 := start(ext1)
	r1 := e1.reserve(png, true)
	e1.upload(r1, png)
	if _, c := e1.finalize(r1.AssetId, nil); c != codes.OK {
		t.Fatal(c)
	}
	legacy := e1.create("image/png")
	e1.do("PUT", legacy.UploadUrl, png)

	// A new deployment writes to "new" by default, with CDN delivery.
	ext2, err := build("new")
	if err != nil {
		t.Fatal(err)
	}
	e2 := start(ext2)
	r2 := e2.reserve([]byte("fresh"), true)
	e2.upload(r2, []byte("fresh"))
	if _, c := e2.finalize(r2.AssetId, nil); c != codes.OK {
		t.Fatal(c)
	}
	if len(newStore.Keys()) != 1 {
		t.Fatalf("new uploads must land in the new store: %v", newStore.Keys())
	}
	// The old asset still resolves through its recorded binding (app URL, read from the old store).
	res, c := e2.resolve(r1.AssetId)
	if c != codes.OK || res.Url != content.AssetPath(r1.AssetId, "original") {
		t.Fatalf("old asset resolve: %v %v", c, res)
	}
	if _, body, _ := e2.do("GET", res.Url, nil); !bytes.Equal(body, png) {
		t.Fatal("old asset bytes not served from the old store")
	}
	if _, body, _ := e2.do("GET", legacy.DownloadUrl, nil); !bytes.Equal(body, png) {
		t.Fatal("legacy URL must stay valid after the writer change")
	}
	// The new asset resolves to the CDN URL of its own binding.
	res, _ = e2.resolve(r2.AssetId)
	if !strings.HasPrefix(res.Url, "https://cdn.example.com/m/blobs/") {
		t.Fatalf("new asset delivery: %q", res.Url)
	}
}

// --- direct delivery and presigned shape ---

func TestPresignedUploadIsBoundedAndExpiring(t *testing.T) {
	e := newEnv(t, flows[3])
	r := e.reserve(png, true)
	u, err := url.Parse(r.Upload.Url)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if r.Upload.Method != "PUT" || q.Get("X-Amz-Expires") != strconv.Itoa(600) || !strings.Contains(q.Get("X-Amz-SignedHeaders"), "content-length") {
		t.Fatalf("presigned URL must bind method, expiry and content-length: %v %v", r.Upload.Method, q)
	}
	if strings.Contains(u.Path, r.AssetId) || !strings.HasPrefix(u.Path, "/media/social/staging/") {
		t.Fatalf("object path must be a random staging key: %s", u.Path)
	}
	if strings.Contains(r.Upload.Url, "blobs/") {
		t.Fatal("upload capability must never point at the final key")
	}
}

func TestDirectOriginAndCDNDelivery(t *testing.T) {
	st, srv := newFakeS3(t, "social/")
	e := newEnvWith(t, flows[3], st, srv, func(o *content.Options) {
		o.Bindings["main"] = content.Binding{Store: st, Delivery: content.BaseURLDelivery{BaseURL: srv.URL + "/media", PathPrefix: "social/"}}
	})
	r := e.reserve(png, true)
	e.upload(r, png)
	e.finalize(r.AssetId, nil)
	res, c := e.resolve(r.AssetId)
	if c != codes.OK || !strings.HasPrefix(res.Url, srv.URL+"/media/social/blobs/") {
		t.Fatalf("origin URL: %v %q", c, res.Url)
	}
	if s, body, _ := e.do("GET", res.Url, nil); s != 200 || !bytes.Equal(body, png) {
		t.Fatalf("direct fetch: %d", s)
	}
}

func TestCloudFrontSignedDelivery(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	clock := lockerstest.NewFakeClock(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	d, err := content.NewCloudFrontSigned("https://d111.cloudfront.net", "m/", "KPAIR", pemKey, 5*time.Minute, clock)
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.Resolve(context.Background(), content.DeliveryAsset{Key: "blobs/abc"})
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(got.URL)
	expires := clock.Now().Add(5 * time.Minute).Unix()
	if u.Query().Get("Key-Pair-Id") != "KPAIR" || u.Query().Get("Expires") != strconv.FormatInt(expires, 10) || !got.ExpiresAt.Equal(clock.Now().Add(5*time.Minute)) {
		t.Fatalf("signed URL: %s", got.URL)
	}
	sig, err := base64.StdEncoding.DecodeString(strings.NewReplacer("-", "+", "_", "=", "~", "/").Replace(u.Query().Get("Signature")))
	if err != nil {
		t.Fatal(err)
	}
	policy := fmt.Sprintf(`{"Statement":[{"Resource":"https://d111.cloudfront.net/m/blobs/abc","Condition":{"DateLessThan":{"AWS:EpochTime":%d}}}]}`, expires)
	h := sha1.Sum([]byte(policy))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA1, h[:], sig); err != nil {
		t.Fatalf("signature does not verify: %v", err)
	}
	if d.Unauthenticated() {
		t.Fatal("signed delivery is not unauthenticated")
	}
}

// --- configuration rules ---

func TestConfigurationRules(t *testing.T) {
	mem := content.NewMemoryStore()
	base := func() content.Options {
		return content.Options{
			Bindings: map[string]content.Binding{"b": {Store: mem, Delivery: content.AppDelivery{}}},
			Classes:  map[string]content.Class{"c": {Writer: "b", Issuer: content.LocalIssuer{}}},
			Legacy:   content.LegacyOptions{Writer: "b"},
		}
	}
	if _, err := content.New(base()); err != nil {
		t.Fatal(err)
	}
	o := base()
	o.Classes["c"] = content.Class{Writer: "b", Issuer: content.LocalIssuer{}, Visibility: content.Private}
	o.Bindings["b"] = content.Binding{Store: mem, Delivery: content.BaseURLDelivery{BaseURL: "https://cdn"}}
	if _, err := content.New(o); err == nil {
		t.Fatal("a private class must not be allowed on unauthenticated direct delivery")
	}
	o = base()
	o.Classes["c"] = content.Class{Writer: "b", Issuer: content.PresignedIssuer{}}
	if _, err := content.New(o); err == nil {
		t.Fatal("presigned uploads need a presigning store")
	}
	o = base()
	o.Classes["c"] = content.Class{Writer: "missing", Issuer: content.LocalIssuer{}}
	if _, err := content.New(o); err == nil {
		t.Fatal("unknown writer binding")
	}
	o = base()
	o.Legacy.Writer = ""
	if _, err := content.New(o); err == nil {
		t.Fatal("legacy writer is required")
	}
}

func TestPrivateClassReadsAreAuthorized(t *testing.T) {
	allow := false
	e := newEnv(t, flows[0], func(o *content.Options) {
		c := o.Classes["media"]
		c.Visibility = content.Private
		o.Classes["media"] = c
		o.AuthorizeRead = func(*http.Request, string) error {
			if allow {
				return nil
			}
			return errors.New("denied")
		}
	})
	r := e.reserve(png, true)
	e.upload(r, png)
	e.finalize(r.AssetId, nil)
	if s, _, _ := e.do("GET", content.AssetPath(r.AssetId, "original"), nil); s != 403 {
		t.Fatalf("unauthorized read: %d", s)
	}
	allow = true
	s, _, h := e.do("GET", content.AssetPath(r.AssetId, "original"), nil)
	if s != 200 || h.Get("Cache-Control") != "private, no-store" {
		t.Fatalf("authorized read: %d %v", s, h)
	}
}

func TestFromConfigBuildsAdapters(t *testing.T) {
	st, srv := newFakeS3(t, "")
	_ = st
	dir := t.TempDir()
	cfg := content.Config{
		PublicBaseURL: "https://social.example.com",
		DefaultClass:  "avatar",
		Legacy:        content.LegacyConfig{Backend: "disk"},
		Backends: map[string]content.BackendConfig{
			"disk": {Type: "filesystem", Path: dir},
			"s3": {Type: "s3", S3: &content.S3Config{Bucket: "media", Endpoint: srv.URL, PathStyle: true, AccessKeyID: "a", SecretAccessKey: "b", Prefix: "p/"},
				Delivery: content.DeliveryConfig{Type: "cdn", BaseURL: "https://cdn.example.com"}},
		},
		Classes: map[string]content.ClassConfig{
			"avatar":   {Backend: "s3", Upload: "presigned", ReservationTTL: "5m"},
			"postcard": {Backend: "disk", Upload: "local", Visibility: content.Private},
		},
	}
	if _, err := content.NewFromConfig(context.Background(), cfg, lockerstest.NewFakeClock(time.Now()), content.Options{}); err != nil {
		t.Fatal(err)
	}
	cfg.Classes["postcard"] = content.ClassConfig{Backend: "s3", Visibility: content.Private}
	if _, err := content.NewFromConfig(context.Background(), cfg, lockerstest.NewFakeClock(time.Now()), content.Options{}); err == nil {
		t.Fatal("private class on a cdn-delivered backend must be rejected")
	}
}

// --- secrets ---

// No capability (upload URL, token, signature, header value) reaches a log line, a slog attribute or
// an error response, on the success paths and the failure paths alike.
func TestCapabilitiesAreNeverLogged(t *testing.T) {
	var buf bytes.Buffer
	oldLog, oldSlog := log.Writer(), slog.Default()
	log.SetOutput(&buf)
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer func() { log.SetOutput(oldLog); slog.SetDefault(oldSlog) }()

	var secrets []string
	var failures strings.Builder // what a caller sees when a request is refused
	refused := func(status int, body []byte, h http.Header) {
		fmt.Fprintf(&failures, "%d %s %v\n", status, body, h)
	}
	for _, f := range []flow{flows[0], flows[3]} {
		e := newEnv(t, f)
		r := e.reserve(png, true)
		secrets = append(secrets, r.Upload.Url)
		if u, _ := url.Parse(r.Upload.Url); u != nil && u.RawQuery != "" {
			secrets = append(secrets, u.RawQuery)
			for _, v := range u.Query() {
				secrets = append(secrets, v...)
			}
		}
		for _, h := range r.Upload.Headers {
			secrets = append(secrets, h.Value)
		}
		secret := e.secrets[r.AssetId]
		secrets = append(secrets, string(secret), hex.EncodeToString(secret), base64.StdEncoding.EncodeToString(secret))
		e.upload(r, png)
		e.upload(r, []byte("tamper")) // exercise error paths too
		e.finalizeWith(r.AssetId, "missing", nil, secret)
		e.finalize(r.AssetId, nil)
		c := e.create("")
		secrets = append(secrets, c.UploadUrl, c.UploadUrl[strings.Index(c.UploadUrl, "?")+1:])
		e.do("PUT", c.UploadUrl, []byte("x"))
		refused(e.do("PUT", c.UploadUrl+"0", []byte("x")))
		refused(e.do("PUT", r.Upload.Url+"0", []byte("x")))
	}
	text := buf.String() + failures.String()
	for _, s := range secrets {
		if len(s) > 8 && strings.Contains(text, s) {
			t.Fatalf("a capability was logged or returned in an error: %q", s)
		}
	}
	if strings.Contains(text, "upload_token") || strings.Contains(text, "X-Amz-Signature") {
		t.Fatalf("query strings were logged: %s", text)
	}
}

var _ = io.EOF

// PresignPut forwards to the wrapped store so presigned classes can use the wrapper.
func (c *crashStore) PresignPut(ctx context.Context, key string, size int64, ttl time.Duration) (content.PresignedPut, error) {
	return c.BlobStore.(content.Presigner).PresignPut(ctx, key, size, ttl)
}
