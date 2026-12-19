// Package content is the Social remote-content extension for the Lockers Go host. It serves the
// legacy CreateContent RPC and /content HTTP paths unchanged, and adds a reserve, upload, finalize
// and resolve lifecycle built from three independently selected adapter contracts: BlobStore,
// UploadIssuer and DeliveryResolver. No adapter type exposes a provider SDK type.
package content

import (
	"context"
	"errors"
	"io"
	"regexp"
	"time"
)

// MaxObjectBytes is the default and absolute upload ceiling (16 MiB), as in the Kotlin service.
const MaxObjectBytes = 16 * 1024 * 1024

var (
	ErrNotFound        = errors.New("content: object not found")
	ErrVersionMismatch = errors.New("content: object version mismatch")
	ErrExists          = errors.New("content: immutable object already exists with other bytes")
	ErrTooLarge        = errors.New("content: object exceeds size limit")
	ErrSizeMismatch    = errors.New("content: object size mismatch")
	ErrInvalidKey      = errors.New("content: invalid object key")
)

// ObjectInfo describes one stored object at one exact version. Version is opaque and only
// comparable for equality with another Version from the same store.
type ObjectInfo struct {
	Key     string
	Version string
	Size    int64
}

// PutOptions bound a staging write.
type PutOptions struct {
	// MaxBytes limits the body (default MaxObjectBytes). Exceeding it yields ErrTooLarge.
	MaxBytes int64
	// ExactSize, when positive, requires the body to be exactly that long (ErrSizeMismatch).
	ExactSize   int64
	ContentType string
}

// FinalizeRequest promotes one exact version of Src to the immutable key Dst.
type FinalizeRequest struct {
	Src, Dst    string
	SrcVersion  string // required
	ContentType string // recorded on Dst when the store keeps it
}

// BlobStore holds object bytes. Keys are random, slash-separated, lower-case tokens chosen by this
// package; they never contain names or profile identifiers. A failed Put or Finalize leaves no
// partial object visible.
type BlobStore interface {
	// Put atomically writes or replaces the object at key (staging semantics).
	Put(ctx context.Context, key string, body io.Reader, opts PutOptions) (ObjectInfo, error)
	// Stat inspects an object. A non-empty version must match exactly (ErrVersionMismatch).
	Stat(ctx context.Context, key, version string) (ObjectInfo, error)
	// Read opens an object. A non-empty version must match exactly (ErrVersionMismatch).
	Read(ctx context.Context, key, version string) (io.ReadCloser, ObjectInfo, error)
	// Finalize promotes exactly SrcVersion of Src to Dst and never overwrites Dst. It is
	// idempotent when Dst already holds the same version, and ErrExists when it holds other bytes.
	// Src is left in place; callers delete it afterwards. Dst is write-protected where the store
	// supports it, and later writes to Src cannot change Dst.
	Finalize(ctx context.Context, req FinalizeRequest) (ObjectInfo, error)
	// Delete removes an object; deleting a missing object succeeds.
	Delete(ctx context.Context, key string) error
}

// PresignedPut is a direct upload request: the client sends Method to URL with Headers and a body
// of exactly the presigned size. URL is a secret capability and must never be logged.
type PresignedPut struct {
	URL     string
	Method  string
	Headers map[string]string
}

// Presigner is implemented by stores that can mint direct-to-store PUT requests.
type Presigner interface {
	PresignPut(ctx context.Context, key string, size int64, ttl time.Duration) (PresignedPut, error)
}

var keyPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*(/[a-z0-9][a-z0-9._-]*)*$`)

// ValidKey reports whether key is a legal object key.
func ValidKey(key string) bool { return len(key) <= 200 && keyPattern.MatchString(key) }

func limitOf(o PutOptions) int64 {
	if o.MaxBytes > 0 && o.MaxBytes < MaxObjectBytes {
		return o.MaxBytes
	}
	return MaxObjectBytes
}

// readLimited reads at most limit bytes, returning ErrTooLarge if the body is longer.
func readLimited(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, ErrTooLarge
	}
	return b, nil
}
