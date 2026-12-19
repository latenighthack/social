package content_test

import (
	"bytes"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	remotecontentv1 "github.com/latenighthack/social/go/gen/remotecontent/v1"
	"github.com/latenighthack/social/go/internal/content"
	"google.golang.org/grpc/codes"
)

func (e *env) create(mime string) *remotecontentv1.CreateContentResponse {
	e.t.Helper()
	var resp remotecontentv1.CreateContentResponse
	if c := e.rpc(legacySvc+"CreateContent", &remotecontentv1.CreateContentRequest{MimeType: mime}, &resp); c != codes.OK {
		e.t.Fatalf("CreateContent: %v", c)
	}
	return &resp
}

// Ported from RemoteContentIntegrationTest, run against every BlobStore.
func TestLegacyParity(t *testing.T) {
	for _, f := range flows[:3] {
		t.Run(f.name, func(t *testing.T) {
			t.Run("create upload download round trips bytes and mime type", func(t *testing.T) {
				e := newEnv(t, f)
				created := e.create("image/png")
				if len(created.ContentId.RawValue) == 0 {
					t.Fatal("empty content id")
				}
				if !strings.HasPrefix(created.UploadUrl, "/content/") || !strings.HasPrefix(created.DownloadUrl, "/content/") {
					t.Fatalf("urls must be root-relative content paths: %q %q", created.UploadUrl, created.DownloadUrl)
				}
				if created.UploadUrl == created.DownloadUrl {
					t.Fatal("upload and download URLs must differ")
				}
				// Reserved but not yet uploaded: not found.
				if s, _, _ := e.do("GET", created.DownloadUrl, nil); s != 404 {
					t.Fatalf("pending download: %d", s)
				}
				bytes9 := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9}
				if s, _, _ := e.do("PUT", created.DownloadUrl, bytes9); s != 403 {
					t.Fatalf("PUT without token: %d", s)
				}
				wrong := created.UploadUrl[:strings.Index(created.UploadUrl, "upload_token=")] + "upload_token=" + content.EncodeID(make([]byte, 32))
				if s, _, _ := e.do("PUT", wrong, bytes9); s != 403 {
					t.Fatalf("PUT with wrong token: %d", s)
				}
				if s, _, _ := e.do("PUT", created.UploadUrl, bytes9); s != 200 {
					t.Fatalf("PUT: %d", s)
				}
				// Identical retry is idempotent; replacing published bytes conflicts.
				if s, _, _ := e.do("PUT", created.UploadUrl, bytes9); s != 200 {
					t.Fatalf("PUT retry: %d", s)
				}
				if s, _, _ := e.do("PUT", created.UploadUrl, []byte{99}); s != 409 {
					t.Fatalf("PUT replace: %d", s)
				}
				s, body, h := e.do("GET", created.DownloadUrl, nil)
				if s != 200 || !bytes.Equal(body, bytes9) || h.Get("Content-Type") != "image/png" {
					t.Fatalf("GET %d %q %q", s, body, h.Get("Content-Type"))
				}
			})
			t.Run("content created without a mime type downloads as octet-stream", func(t *testing.T) {
				e := newEnv(t, f)
				c := e.create("")
				e.do("PUT", c.UploadUrl, []byte{42})
				s, body, h := e.do("GET", c.DownloadUrl, nil)
				if s != 200 || !bytes.Equal(body, []byte{42}) || h.Get("Content-Type") != "application/octet-stream" {
					t.Fatalf("GET %d %q %q", s, body, h.Get("Content-Type"))
				}
			})
			t.Run("active content is downloaded without execution privileges", func(t *testing.T) {
				e := newEnv(t, f)
				c := e.create("text/html")
				e.do("PUT", c.UploadUrl, []byte("<script>alert(1)</script>"))
				_, _, h := e.do("GET", c.DownloadUrl, nil)
				if h.Get("Content-Type") != "application/octet-stream" || h.Get("X-Content-Type-Options") != "nosniff" ||
					!strings.HasPrefix(h.Get("Content-Disposition"), "attachment") || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
					t.Fatalf("unsafe headers: %v", h)
				}
			})
			t.Run("safe inline types keep nosniff and CSP but no attachment", func(t *testing.T) {
				e := newEnv(t, f)
				c := e.create("video/mp4")
				e.do("PUT", c.UploadUrl, []byte{1})
				_, _, h := e.do("GET", c.DownloadUrl, nil)
				if h.Get("Content-Type") != "video/mp4" || h.Get("Content-Disposition") != "" ||
					h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Security-Policy") == "" {
					t.Fatalf("headers: %v", h)
				}
			})
			t.Run("oversized uploads are rejected before persistence", func(t *testing.T) {
				e := newEnv(t, f, func(o *content.Options) { o.Legacy.MaxUploadBytes = 32 })
				c := e.create("")
				if s, _, _ := e.do("PUT", c.UploadUrl, make([]byte, 33)); s != 413 {
					t.Fatalf("PUT: %d", s)
				}
				if s, _, _ := e.do("GET", c.DownloadUrl, nil); s != 404 {
					t.Fatalf("GET: %d", s)
				}
				if s, _, _ := e.do("PUT", c.UploadUrl, make([]byte, 32)); s != 200 {
					t.Fatalf("a within-limit retry must still work: %d", s)
				}
			})
			t.Run("malformed ids and tokens", func(t *testing.T) {
				e := newEnv(t, f)
				if s, _, _ := e.do("GET", "/content/!!", nil); s != 400 {
					t.Fatalf("bad id GET: %d", s)
				}
				if s, _, _ := e.do("PUT", "/content/!!?upload_token=x", nil); s != 400 {
					t.Fatalf("bad id PUT: %d", s)
				}
				if s, _, _ := e.do("GET", "/content/"+content.EncodeID([]byte("unknown-id-12345")), nil); s != 404 {
					t.Fatalf("unknown id: %d", s)
				}
				// A well-formed token for an unknown id is a rejected capability, not a 404.
				u := "/content/" + content.EncodeID([]byte("unknown-id-12345")) + "?upload_token=" + content.EncodeID(make([]byte, 32))
				if s, _, _ := e.do("PUT", u, []byte{1}); s != 403 {
					t.Fatalf("unknown id PUT: %d", s)
				}
				if s, _, _ := e.do("PUT", "/content/"+content.EncodeID([]byte("x"))+"?upload_token="+content.EncodeID([]byte("short")), nil); s != 403 {
					t.Fatalf("short token: %d", s)
				}
			})
			t.Run("reservation expires after fifteen minutes", func(t *testing.T) {
				e := newEnv(t, f)
				c := e.create("")
				e.srv.Clock.Advance(15 * time.Minute)
				if s, _, _ := e.do("PUT", c.UploadUrl, []byte{1}); s != 403 {
					t.Fatalf("expired PUT: %d", s)
				}
			})
		})
	}
}

func TestLegacyCreateValidationAndBudget(t *testing.T) {
	e := newEnv(t, flows[0])
	for _, bad := range []string{strings.Repeat("a", 129), "image/png\nx"} {
		if c := e.rpc(legacySvc+"CreateContent", &remotecontentv1.CreateContentRequest{MimeType: bad}, nil); c != codes.InvalidArgument {
			t.Fatalf("mime %q: %v", bad, c)
		}
	}
	for i := 0; i < 120; i++ {
		if c := e.rpc(legacySvc+"CreateContent", &remotecontentv1.CreateContentRequest{}, nil); c != codes.OK {
			t.Fatalf("call %d: %v", i, c)
		}
	}
	if c := e.rpc(legacySvc+"CreateContent", &remotecontentv1.CreateContentRequest{}, nil); c != codes.ResourceExhausted {
		t.Fatalf("121st call: %v", c)
	}
	e.srv.Clock.Advance(time.Minute)
	if c := e.rpc(legacySvc+"CreateContent", &remotecontentv1.CreateContentRequest{}, nil); c != codes.OK {
		t.Fatalf("after window: %v", c)
	}
}

// Ported from ContentQuotaTest: reservations and publications share one budget and expired
// reservations release it.
func TestLegacyQuota(t *testing.T) {
	e := newEnv(t, flows[0], func(o *content.Options) { o.Quota.MaxStoredBytes = 16 << 20 })
	first := e.create("")
	if c := e.rpc(legacySvc+"CreateContent", &remotecontentv1.CreateContentRequest{}, nil); c != codes.ResourceExhausted {
		t.Fatalf("second reservation must exceed the budget: %v", c)
	}
	_ = first
	e.srv.Clock.Advance(15 * time.Minute)
	if c := e.rpc(legacySvc+"CreateContent", &remotecontentv1.CreateContentRequest{}, nil); c != codes.OK {
		t.Fatalf("expired reservations must release the budget: %v", c)
	}
}

func TestLegacyCountQuotaIncludesPublications(t *testing.T) {
	e := newEnv(t, flows[0], func(o *content.Options) { o.Quota.MaxCount = 1 })
	c := e.create("")
	e.do("PUT", c.UploadUrl, []byte{1})
	e.srv.Clock.Advance(time.Hour)
	if code := e.rpc(legacySvc+"CreateContent", &remotecontentv1.CreateContentRequest{}, nil); code != codes.ResourceExhausted {
		t.Fatalf("published content must keep counting: %v", code)
	}
}

// Ported from AtomicFilePublicationTest: readers only ever see complete published bytes.
func TestLegacyAtomicPublication(t *testing.T) {
	e := newEnv(t, flows[1])
	c := e.create("image/png")
	data := make([]byte, 4<<20)
	for i := range data {
		data[i] = byte(i % 251)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); e.do("PUT", c.UploadUrl, data) }()
	for i := 0; i < 100; i++ {
		if s, body, _ := e.do("GET", c.DownloadUrl, nil); s == 200 && !bytes.Equal(body, data) {
			t.Fatalf("observed %d partial bytes", len(body))
		}
	}
	wg.Wait()
	if s, body, _ := e.do("GET", c.DownloadUrl, nil); s != 200 || !bytes.Equal(body, data) {
		t.Fatal("published bytes differ")
	}
}

// A body that ends before its Content-Length publishes nothing and the capability stays usable.
func TestLegacyInterruptedUpload(t *testing.T) {
	e := newEnv(t, flows[1])
	c := e.create("")
	conn, err := net.Dial("tcp", strings.TrimPrefix(e.srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	conn.Write([]byte("PUT " + c.UploadUrl + " HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\npartial"))
	conn.Close()
	time.Sleep(50 * time.Millisecond)
	if s, _, _ := e.do("GET", c.DownloadUrl, nil); s != 404 {
		t.Fatalf("interrupted upload must not publish: %d", s)
	}
	if s, _, _ := e.do("PUT", c.UploadUrl, []byte("whole")); s != 200 {
		t.Fatalf("retry: %d", s)
	}
}
