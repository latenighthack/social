package content_test

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
	"github.com/latenighthack/social/go/internal/content"
	"github.com/latenighthack/social/go/internal/content/blobtest"
)

// newFakeS3 starts an in-process S3 and returns a store configured like an S3-compatible endpoint.
func newFakeS3(t testing.TB, prefix string) (*content.S3Store, *httptest.Server) {
	t.Helper()
	backend := s3mem.New()
	fake := gofakes3.New(backend)
	srv := httptest.NewServer(fake.Server())
	t.Cleanup(srv.Close)
	st, err := content.NewS3Store(context.Background(), content.S3Config{
		Bucket: "media", Region: "us-east-1", Endpoint: srv.URL, PathStyle: true, Prefix: prefix,
		AccessKeyID: "AKIATEST", SecretAccessKey: "secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.CreateBucket("media"); err != nil {
		t.Fatal(err)
	}
	return st, srv
}

func TestBlobStoreConformance(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		blobtest.Run(t, func(*testing.T) content.BlobStore { return content.NewMemoryStore() })
	})
	t.Run("filesystem", func(t *testing.T) {
		blobtest.Run(t, func(t *testing.T) content.BlobStore {
			st, err := content.NewFileStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			return st
		})
	})
	t.Run("s3", func(t *testing.T) {
		blobtest.Run(t, func(t *testing.T) content.BlobStore { st, _ := newFakeS3(t, "social/"); return st })
	})
}
