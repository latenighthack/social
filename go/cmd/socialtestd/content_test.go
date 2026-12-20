package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	remotecontentv1 "github.com/latenighthack/social/go/gen/remotecontent/v1"
	"github.com/latenighthack/social/go/socialtest"
)

// TestContentAdapters boots socialtestd with each content adapter the KMP large tests use and runs
// reserve -> PUT -> finalize -> resolve -> GET, a duplicate finalize, an overwrite after finalize
// and the legacy CreateContent flow.
func TestContentAdapters(t *testing.T) {
	for _, tc := range []struct {
		name string
		args func(t *testing.T) ([]string, *atomic.Int64)
	}{
		{"filesystem", func(t *testing.T) ([]string, *atomic.Int64) {
			return []string{"-content-store", "filesystem", "-content-dir", t.TempDir()}, nil
		}},
		{"s3-presigned", func(*testing.T) ([]string, *atomic.Int64) {
			return []string{"-content-store", "s3", "-content-s3-fake", "-content-upload", "presigned"}, nil
		}},
		{"s3-cdn", func(t *testing.T) ([]string, *atomic.Int64) {
			s3Addr := freeAddr(t)
			origin, _ := url.Parse("http://" + s3Addr + "/" + contentBucket + "/" + contentS3Prefix)
			hits := &atomic.Int64{}
			proxy := httputil.NewSingleHostReverseProxy(origin)
			cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				r.URL.Path = strings.TrimPrefix(r.URL.Path, "/")
				proxy.ServeHTTP(w, r)
			}))
			t.Cleanup(cdn.Close)
			return []string{"-content-store", "s3", "-content-s3-fake", "-content-s3-fake-addr", s3Addr,
				"-content-upload", "presigned", "-content-cdn-base-url", cdn.URL}, hits
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, cdnHits := tc.args(t)
			base, stop := startSocialtestd(t, args)
			defer stop()
			ctx := context.Background()
			c := socialtest.NewClient(base)
			const svc = "/com.latenighthack.social.remotecontent.v1.RemoteAssets/"
			data := []byte("ciphertext-bytes-for-" + tc.name)
			digest := sha256.Sum256(data)
			// The per-asset upload secret; the reservation carries only its commitment.
			secret := make([]byte, 32)
			_, _ = rand.Read(secret)
			commitment := sha256.Sum256(append([]byte("social.remote-content.upload-secret.v1"), secret...))

			var reserved remotecontentv1.ReserveAssetResponse
			if err := c.Call(ctx, svc+"ReserveAsset", &remotecontentv1.ReserveAssetRequest{Variant: "original", SizeBytes: int64(len(data)), UploadCommitment: commitment[:]}, &reserved); err != nil {
				t.Fatal(err)
			}
			if status := send(t, reserved.Upload, data); status != http.StatusOK {
				t.Fatalf("PUT: %d", status)
			}
			finalize := &remotecontentv1.FinalizeAssetRequest{AssetId: reserved.AssetId, Variant: "original", Sha256: digest[:], UploadSecret: secret}
			for i := 0; i < 2; i++ { // the second finalize is a duplicate and must succeed identically
				var fin remotecontentv1.FinalizeAssetResponse
				if err := c.Call(ctx, svc+"FinalizeAsset", finalize, &fin); err != nil || !bytes.Equal(fin.Sha256, digest[:]) {
					t.Fatalf("finalize %d: %v %x", i, err, fin.Sha256)
				}
			}
			// Overwriting after finalize never changes the accepted bytes.
			other := bytes.Repeat([]byte{'x'}, len(data))
			if status := send(t, reserved.Upload, other); tc.name == "filesystem" && status != http.StatusConflict {
				t.Fatalf("overwrite PUT: %d", status)
			}
			otherDigest := sha256.Sum256(other)
			if err := c.Call(ctx, svc+"FinalizeAsset", &remotecontentv1.FinalizeAssetRequest{AssetId: reserved.AssetId, Variant: "original", Sha256: otherDigest[:], UploadSecret: secret}, &remotecontentv1.FinalizeAssetResponse{}); err == nil {
				t.Fatal("finalize with another digest succeeded")
			}
			var resolved remotecontentv1.ResolveAssetResponse
			if err := c.Call(ctx, svc+"ResolveAsset", &remotecontentv1.ResolveAssetRequest{AssetId: reserved.AssetId, Variant: "original"}, &resolved); err != nil {
				t.Fatal(err)
			}
			if got := get(t, resolved.Url); got != string(data) {
				t.Fatalf("GET %q", got)
			}
			if cdnHits != nil && cdnHits.Load() == 0 {
				t.Fatal("the resolved URL did not go through the CDN")
			}

			// The legacy flow is unchanged: CreateContent, PUT the upload URL, GET the download URL.
			var created remotecontentv1.CreateContentResponse
			if err := c.Call(ctx, "/com.latenighthack.social.remotecontent.v1.RemoteContent/CreateContent", &remotecontentv1.CreateContentRequest{MimeType: "image/png"}, &created); err != nil {
				t.Fatal(err)
			}
			if status := send(t, &remotecontentv1.UploadCapability{Url: created.UploadUrl, Method: http.MethodPut}, []byte("legacy")); status != http.StatusOK {
				t.Fatalf("legacy PUT: %d", status)
			}
			if got := get(t, created.DownloadUrl); got != "legacy" {
				t.Fatalf("legacy GET %q", got)
			}
		})
	}
}

func TestContentS3NeedsTheFake(t *testing.T) {
	err := runWith(context.Background(), []string{"-addr", "127.0.0.1:0", "-content-store", "s3"}, io.Discard, func(string) string { return "" })
	if err == nil || !strings.Contains(err.Error(), "-content-s3-fake") {
		t.Fatalf("err %v", err)
	}
}

func startSocialtestd(t *testing.T, args []string) (string, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- runWith(ctx, append([]string{"-addr", "127.0.0.1:0"}, args...), pw, func(string) string { return "" })
	}()
	line, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "READY ") {
		cancel()
		t.Fatalf("line %q err %v (%v)", line, err, <-done)
	}
	return "http://" + strings.TrimSpace(strings.TrimPrefix(line, "READY ")), func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}

func send(t *testing.T, up *remotecontentv1.UploadCapability, body []byte) int {
	t.Helper()
	req, err := http.NewRequest(up.Method, up.Url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range up.Headers {
		req.Header.Set(h.Name, h.Value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}
