package content_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/latenighthack/lockers/go/lockers"
	"github.com/latenighthack/lockers/go/lockerstest"
	remotecontentv1 "github.com/latenighthack/social/go/gen/remotecontent/v1"
	"github.com/latenighthack/social/go/internal/content"
	"github.com/latenighthack/social/go/internal/pgtest"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

const (
	assetsSvc = "/api/com.latenighthack.social.remotecontent.v1.RemoteAssets/"
	legacySvc = "/api/com.latenighthack.social.remotecontent.v1.RemoteContent/"
)

// env is one running host with the extension mounted.
type env struct {
	t     *testing.T
	srv   *lockerstest.Server
	ext   *content.Extension
	store content.BlobStore
	s3    *httptest.Server // the fake S3 when the store is S3
	flow  flow
	// secrets holds each reserved asset's upload secret, as the client does.
	secrets map[string][]byte
}

type flow struct {
	name      string
	presigned bool
	newStore  func(t *testing.T) (content.BlobStore, *httptest.Server)
}

func memStore(*testing.T) (content.BlobStore, *httptest.Server) { return content.NewMemoryStore(), nil }
func fsStore(t *testing.T) (content.BlobStore, *httptest.Server) {
	st, err := content.NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return st, nil
}
func s3Store(t *testing.T) (content.BlobStore, *httptest.Server) {
	st, srv := newFakeS3(t, "social/")
	return st, srv
}

// flows are the upload/storage combinations the lifecycle tests run against.
var flows = []flow{
	{"local-memory", false, memStore},
	{"local-filesystem", false, fsStore},
	{"local-s3", false, s3Store},
	{"presigned-s3", true, s3Store},
}

type tweak func(*content.Options)

func newEnv(t *testing.T, f flow, tweaks ...tweak) *env {
	t.Helper()
	store, s3srv := f.newStore(t)
	return newEnvWith(t, f, store, s3srv, tweaks...)
}

func newEnvWith(t *testing.T, f flow, store content.BlobStore, s3srv *httptest.Server, tweaks ...tweak) *env {
	t.Helper()
	return startEnv(t, f, store, s3srv, nil, tweaks...)
}

// newEnvOn runs the host on the given storage (see forEachStorage).
func newEnvOn(t *testing.T, f flow, storage []lockerstest.Option) *env {
	t.Helper()
	store, s3srv := f.newStore(t)
	return startEnv(t, f, store, s3srv, storage)
}

// forEachStorage runs fn with the host on memory, a SQLite file and PostgreSQL (skipped when
// unavailable; see internal/pgtest).
func forEachStorage(t *testing.T, fn func(t *testing.T, storage []lockerstest.Option)) {
	t.Run("memory", func(t *testing.T) { fn(t, nil) })
	t.Run("sqlite", func(t *testing.T) {
		dsn := filepath.Join(t.TempDir(), "content.sqlite")
		fn(t, []lockerstest.Option{lockerstest.WithConfig(func(c *lockers.Config) { c.Storage, c.DSN = lockers.StorageSQLite, dsn })})
	})
	t.Run("postgres", func(t *testing.T) {
		pgtest.Skip(t)
		dsn := pgtest.DSN(t, "content")
		fn(t, []lockerstest.Option{lockerstest.WithConfig(func(c *lockers.Config) { c.Storage, c.DSN = lockers.StoragePostgres, dsn })})
	})
}

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.Stop()
	os.Exit(code)
}

func startEnv(t *testing.T, f flow, store content.BlobStore, s3srv *httptest.Server, storage []lockerstest.Option, tweaks ...tweak) *env {
	t.Helper()
	var issuer content.UploadIssuer = content.LocalIssuer{}
	if f.presigned {
		issuer = content.PresignedIssuer{}
	}
	opts := content.Options{
		Bindings:     map[string]content.Binding{"main": {Store: store, Delivery: content.AppDelivery{}}},
		Classes:      map[string]content.Class{"media": {Writer: "main", Issuer: issuer, ReservationTTL: 10 * time.Minute}},
		DefaultClass: "media",
		Legacy:       content.LegacyOptions{Writer: "main"},
	}
	for _, tw := range tweaks {
		tw(&opts)
	}
	ext, err := content.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	srv := lockerstest.Start(t, append(storage, lockerstest.WithExtension(ext))...)
	return &env{t: t, srv: srv, ext: ext, store: store, s3: s3srv, flow: f}
}

// rpc calls a ktbuf unary method and returns the gRPC status code.
func (e *env) rpc(path string, req, resp proto.Message) codes.Code {
	e.t.Helper()
	c, _ := e.call(path, req, resp)
	return c
}

// call is rpc that also returns the status message.
func (e *env) call(path string, req, resp proto.Message) (codes.Code, string) {
	e.t.Helper()
	body, _ := proto.Marshal(req)
	r, err := http.Post(e.srv.URL+path, "application/proto", bytes.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	defer r.Body.Close()
	data, _ := io.ReadAll(r.Body)
	code, _ := strconv.Atoi(r.Header.Get("grpc-status"))
	if code == 0 && resp != nil {
		if err := proto.Unmarshal(data, resp); err != nil {
			e.t.Fatal(err)
		}
	}
	return codes.Code(code), r.Header.Get("grpc-message")
}

func sum(b []byte) []byte { s := sha256.Sum256(b); return s[:] }

// newSecret is a fresh per-asset upload secret.
func newSecret() []byte {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

// commit is the documented commitment to an upload secret, computed independently of the service.
func commit(secret []byte) []byte {
	return sum(append([]byte("social.remote-content.upload-secret.v1"), secret...))
}

func (e *env) reserve(data []byte, withDigest bool) *remotecontentv1.ReserveAssetResponse {
	e.t.Helper()
	secret := newSecret()
	req := &remotecontentv1.ReserveAssetRequest{Variant: "original", MimeType: "image/png", SizeBytes: int64(len(data)), UploadCommitment: commit(secret)}
	if withDigest {
		req.Sha256 = sum(data)
	}
	var resp remotecontentv1.ReserveAssetResponse
	if c := e.rpc(assetsSvc+"ReserveAsset", req, &resp); c != codes.OK {
		e.t.Fatalf("reserve: %v", c)
	}
	if e.secrets == nil {
		e.secrets = map[string][]byte{}
	}
	e.secrets[resp.AssetId] = secret
	return &resp
}

// finalize finalizes the original variant with the secret the asset was reserved with.
func (e *env) finalize(assetID string, digest []byte) (*remotecontentv1.FinalizeAssetResponse, codes.Code) {
	e.t.Helper()
	return e.finalizeWith(assetID, "original", digest, e.secrets[assetID])
}

func (e *env) finalizeWith(assetID, variant string, digest, secret []byte) (*remotecontentv1.FinalizeAssetResponse, codes.Code) {
	e.t.Helper()
	var resp remotecontentv1.FinalizeAssetResponse
	c := e.rpc(assetsSvc+"FinalizeAsset", &remotecontentv1.FinalizeAssetRequest{AssetId: assetID, Variant: variant, Sha256: digest, UploadSecret: secret}, &resp)
	return &resp, c
}

func (e *env) resolve(assetID string) (*remotecontentv1.ResolveAssetResponse, codes.Code) {
	e.t.Helper()
	var resp remotecontentv1.ResolveAssetResponse
	c := e.rpc(assetsSvc+"ResolveAsset", &remotecontentv1.ResolveAssetRequest{AssetId: assetID, Variant: "original"}, &resp)
	return &resp, c
}

// abs makes service-relative URLs absolute.
func (e *env) abs(u string) string {
	if strings.HasPrefix(u, "/") {
		return e.srv.URL + u
	}
	return u
}

func (e *env) do(method, url string, body []byte, headers ...map[string]string) (int, []byte, http.Header) {
	e.t.Helper()
	req, err := http.NewRequest(method, e.abs(url), bytes.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	for _, h := range headers {
		for k, v := range h {
			req.Header.Set(k, v)
		}
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer r.Body.Close()
	data, _ := io.ReadAll(r.Body)
	return r.StatusCode, data, r.Header
}

// upload performs the PUT the capability describes.
func (e *env) upload(resp *remotecontentv1.ReserveAssetResponse, data []byte) int {
	e.t.Helper()
	h := map[string]string{}
	for _, x := range resp.GetUpload().GetHeaders() {
		h[x.Name] = x.Value
	}
	status, _, _ := e.do(resp.GetUpload().GetMethod(), resp.GetUpload().GetUrl(), data, h)
	return status
}

// eventually polls for conditions that depend on asynchronous scheduler wakes.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (e *env) keys() []string {
	if m, ok := e.store.(*content.MemoryStore); ok {
		return m.Keys()
	}
	return nil
}

var _ = context.Background
