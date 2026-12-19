package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"

	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
	"github.com/latenighthack/lockers/go/lockers"
	"github.com/latenighthack/social/go/internal/content"
)

// contentOptions select the remote-content adapters socialtestd serves. Store "" disables content.
type contentOptions struct {
	// store is "filesystem" or "s3" (SOCIALTESTD_CONTENT_STORE).
	store string
	// dir is the filesystem root; empty uses a temporary directory removed on exit.
	dir string
	// s3Fake runs an in-process S3-compatible fake (gofakes3) on s3FakeAddr. The s3 store needs it:
	// socialtestd never talks to a real bucket.
	s3Fake     bool
	s3FakeAddr string
	// upload is "local" (service PUT) or "presigned" (direct PUT to the store; s3 only).
	upload string
	// cdnBaseURL, when set, delivers finalized objects from that base URL by object key, as an
	// unsigned CDN in front of the store would. The class is then public: the bytes are ciphertext.
	cdnBaseURL string
}

const (
	contentClass    = "avatar"
	contentBucket   = "media"
	contentS3Prefix = "social/"
)

// newContent builds the remote-content extension for o, served at publicBase. The returned
// cleanup stops the fake S3 and removes a temporary filesystem root.
func newContent(ctx context.Context, o contentOptions, publicBase string) (lockers.Extension, func(), error) {
	cleanup := func() {}
	backend := content.BackendConfig{}
	switch o.store {
	case "filesystem":
		dir := o.dir
		if dir == "" {
			tmp, err := os.MkdirTemp("", "socialtestd-content-")
			if err != nil {
				return nil, cleanup, err
			}
			dir, cleanup = tmp, func() { _ = os.RemoveAll(tmp) }
		}
		backend = content.BackendConfig{Type: "filesystem", Path: dir}
	case "s3":
		if !o.s3Fake {
			return nil, cleanup, errors.New("-content-store=s3 needs -content-s3-fake")
		}
		endpoint, stop, err := startFakeS3(o.s3FakeAddr)
		if err != nil {
			return nil, cleanup, err
		}
		cleanup = stop
		backend = content.BackendConfig{Type: "s3", S3: &content.S3Config{
			Bucket: contentBucket, Region: "us-east-1", Endpoint: endpoint, PathStyle: true, Prefix: contentS3Prefix,
			AccessKeyID: "socialtestd", SecretAccessKey: "socialtestd",
		}}
	default:
		return nil, cleanup, fmt.Errorf("unknown -content-store %q", o.store)
	}
	if o.cdnBaseURL != "" {
		backend.Delivery = content.DeliveryConfig{Type: "cdn", BaseURL: o.cdnBaseURL}
	}
	cfg := content.Config{
		PublicBaseURL: publicBase,
		DefaultClass:  contentClass,
		Legacy:        content.LegacyConfig{Backend: "main"},
		Backends:      map[string]content.BackendConfig{"main": backend},
		Classes:       map[string]content.ClassConfig{contentClass: {Backend: "main", Upload: o.upload, Visibility: content.Public}},
	}
	ext, err := content.NewFromConfig(ctx, cfg, lockers.SystemClock{}, content.Options{})
	if err != nil {
		cleanup()
		return nil, func() {}, err
	}
	return ext, cleanup, nil
}

// startFakeS3 serves an in-memory S3-compatible endpoint with the content bucket on addr.
func startFakeS3(addr string) (string, func(), error) {
	backend := s3mem.New()
	if err := backend.CreateBucket(contentBucket); err != nil {
		return "", nil, err
	}
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return "", nil, err
	}
	srv := &http.Server{Handler: gofakes3.New(backend).Server()}
	go func() { _ = srv.Serve(l) }()
	return "http://" + l.Addr().String(), func() { _ = srv.Close() }, nil
}
