package content

import (
	"context"
	"encoding/base64"
	"errors"
	"net/url"
	"strings"
	"time"
)

// UploadRequest asks an issuer for a write capability scoped to one staging object.
type UploadRequest struct {
	AssetID, Variant string
	Key              string // staging key in Store
	Store            BlobStore
	Size             int64 // exact size the capability allows
	Now, ExpiresAt   time.Time
	Token            []byte // random per-reservation secret, used only by token-based issuers
}

// Upload is the client-facing capability. URL is a secret and must never be logged.
type Upload struct {
	URL     string
	Method  string
	Headers map[string]string
}

// UploadIssuer mints scoped, size-bounded, expiring upload capabilities.
type UploadIssuer interface {
	// Supports rejects, at configuration time, a store this issuer cannot work with.
	Supports(store BlobStore) error
	// UsesToken reports whether the service itself authenticates the upload with Token (the
	// service stores only its hash). Direct-to-store issuers return false.
	UsesToken() bool
	Issue(ctx context.Context, req UploadRequest) (Upload, error)
}

// LocalIssuer issues authenticated service PUT URLs (/content/assets/{id}/{variant}).
type LocalIssuer struct{ BaseURL string }

func (LocalIssuer) Supports(BlobStore) error { return nil }
func (LocalIssuer) UsesToken() bool          { return true }
func (l LocalIssuer) Issue(_ context.Context, r UploadRequest) (Upload, error) {
	u := joinBase(l.BaseURL, AssetPath(r.AssetID, r.Variant)) + "?upload_token=" + EncodeID(r.Token)
	return Upload{URL: u, Method: "PUT"}, nil
}

// PresignedIssuer issues presigned direct PUTs for stores that implement Presigner. The signature
// binds the exact content length and the expiry.
type PresignedIssuer struct{}

func (PresignedIssuer) Supports(s BlobStore) error {
	if _, ok := s.(Presigner); !ok {
		return errors.New("content: presigned uploads need a store that can presign (s3)")
	}
	return nil
}
func (PresignedIssuer) UsesToken() bool { return false }
func (PresignedIssuer) Issue(ctx context.Context, r UploadRequest) (Upload, error) {
	p, ok := r.Store.(Presigner)
	if !ok {
		return Upload{}, errors.New("content: store cannot presign")
	}
	ttl := r.ExpiresAt.Sub(r.Now)
	if ttl <= 0 {
		return Upload{}, errors.New("content: upload already expired")
	}
	put, err := p.PresignPut(ctx, r.Key, r.Size, ttl)
	if err != nil {
		return Upload{}, err
	}
	return Upload{URL: put.URL, Method: put.Method, Headers: put.Headers}, nil
}

// EncodeID is the URL-safe, unpadded base64 used for ids and tokens in paths and queries.
func EncodeID(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// DecodeID is the strict inverse of EncodeID; empty or malformed input yields nil.
func DecodeID(s string) []byte {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(b) == 0 {
		return nil
	}
	return b
}

// ContentPath is the legacy HTTP root.
const ContentPath = "/content"

// AssetPath is the stable application path of an asset variant (upload and download share it; the
// method and the capability distinguish them).
func AssetPath(assetID, variant string) string {
	return ContentPath + "/assets/" + url.PathEscape(assetID) + "/" + url.PathEscape(variant)
}

func joinBase(base, path string) string {
	if strings.TrimSpace(base) == "" {
		return path
	}
	return strings.TrimRight(base, "/") + path
}
