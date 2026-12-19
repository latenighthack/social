package content

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	remotecontentv1 "github.com/latenighthack/social/go/gen/remotecontent/v1"
	"github.com/latenighthack/social/go/internal/host"
)

const (
	// SweepPartition is the one-shot wake partition used for reservation expiry.
	SweepPartition = "remote-content.expiry"
	// CleanupGrace is how long after a reservation's deadline its leftovers are removed. It covers
	// clock skew against a presigned URL's own expiry so a last-moment upload cannot be orphaned.
	CleanupGrace = 2 * time.Minute

	legacyClass      = "legacy"
	legacyTTL        = 15 * time.Minute
	sweepBatch       = 100
	sweepRetryDelay  = time.Minute
	defaultAssetTTL  = 15 * time.Minute
	maxMimeLength    = 128
	legacyBudgetRate = 120 // CreateContent calls per minute per instance, as in the Kotlin service
)

// Visibility selects delivery policy for a media class.
type Visibility string

const (
	Public  Visibility = "public"
	Private Visibility = "private"
)

// Binding is one backend: where bytes live and how finalized assets stored there are fetched. An
// asset records its binding name forever, so it keeps resolving through this binding even when the
// default writer for new uploads moves elsewhere. Keep a binding configured while it holds assets.
type Binding struct {
	Store    BlobStore
	Delivery DeliveryResolver
}

// Class is the policy for one media class (for example avatar or postcard).
type Class struct {
	Writer         string // binding that receives new reservations
	Issuer         UploadIssuer
	Visibility     Visibility
	CacheControl   string        // default: public immutable for Public, private no-store for Private
	MaxBytes       int64         // per-object ceiling, default MaxObjectBytes
	ReservationTTL time.Duration // default 15 minutes
}

// LegacyOptions configure the original CreateContent RPC and /content/{id} paths.
type LegacyOptions struct {
	Writer         string // binding for legacy content
	BaseURL        string // blank gives root-relative URLs, as the Kotlin service does
	MaxUploadBytes int64  // default 16 MiB
}

// Quota bounds stored and reserved bytes and object count across all objects.
type Quota struct {
	MaxStoredBytes int64 // default 2 GiB
	MaxCount       int   // default 10000
}

// Options compose the extension from adapters.
type Options struct {
	Bindings     map[string]Binding
	Classes      map[string]Class
	DefaultClass string
	Legacy       LegacyOptions
	Quota        Quota
	// Owner derives the caller identity recorded at reserve and checked at finalize. Nil means
	// anonymous (the legacy service had no caller identity either).
	Owner func(ctx context.Context) string
	// AuthorizeRead gates application downloads of Private classes before any bytes are served.
	AuthorizeRead func(r *http.Request, class string) error
}

// Extension is the remote-content host.Extension.
type Extension struct {
	opts Options

	deps    host.HostDeps
	sched   host.WorkScheduler
	db      db
	cancel  func()
	sweepMu sync.Mutex

	budgetMu    sync.Mutex
	budgetStart time.Time
	budgetLeft  int
	uploadSlots chan struct{}
}

var _ host.Extension = (*Extension)(nil)

// New validates opts and returns the extension.
func New(opts Options) (*Extension, error) {
	if opts.Legacy.MaxUploadBytes <= 0 {
		opts.Legacy.MaxUploadBytes = MaxObjectBytes
	}
	if opts.Quota.MaxStoredBytes <= 0 {
		opts.Quota.MaxStoredBytes = 2 << 30
	}
	if opts.Quota.MaxCount <= 0 {
		opts.Quota.MaxCount = 10_000
	}
	if opts.Quota.MaxStoredBytes < MaxObjectBytes {
		return nil, errors.New("content: quota must allow at least one 16 MiB object")
	}
	if opts.Legacy.Writer == "" {
		return nil, errors.New("content: legacy writer binding is required")
	}
	if _, ok := opts.Bindings[opts.Legacy.Writer]; !ok {
		return nil, fmt.Errorf("content: legacy writer %q is not a binding", opts.Legacy.Writer)
	}
	for name, b := range opts.Bindings {
		if b.Store == nil || b.Delivery == nil {
			return nil, fmt.Errorf("content: binding %q needs a store and a delivery resolver", name)
		}
	}
	classes := map[string]Class{}
	for name, c := range opts.Classes {
		if !regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`).MatchString(name) || name == legacyClass {
			return nil, fmt.Errorf("content: invalid class name %q", name)
		}
		b, ok := opts.Bindings[c.Writer]
		if !ok {
			return nil, fmt.Errorf("content: class %q writer %q is not a binding", name, c.Writer)
		}
		if c.Issuer == nil {
			return nil, fmt.Errorf("content: class %q needs an upload issuer", name)
		}
		if err := c.Issuer.Supports(b.Store); err != nil {
			return nil, fmt.Errorf("content: class %q: %w", name, err)
		}
		switch c.Visibility {
		case "":
			c.Visibility = Public
		case Public, Private:
		default:
			return nil, fmt.Errorf("content: class %q has unknown visibility %q", name, c.Visibility)
		}
		if c.MaxBytes <= 0 || c.MaxBytes > MaxObjectBytes {
			c.MaxBytes = MaxObjectBytes
		}
		if c.ReservationTTL <= 0 {
			c.ReservationTTL = defaultAssetTTL
		}
		if c.CacheControl == "" {
			if c.Visibility == Private {
				c.CacheControl = "private, no-store"
			} else {
				c.CacheControl = "public, max-age=31536000, immutable"
			}
		}
		classes[name] = c
	}
	// A private class must never be written to a binding whose delivery skips application policy.
	for name, c := range classes {
		if c.Visibility == Private && opts.Bindings[c.Writer].Delivery.Unauthenticated() {
			return nil, fmt.Errorf("content: private class %q writes to binding %q whose delivery bypasses authorization", name, c.Writer)
		}
	}
	opts.Classes = classes
	if opts.DefaultClass != "" {
		if _, ok := classes[opts.DefaultClass]; !ok {
			return nil, fmt.Errorf("content: default class %q is not configured", opts.DefaultClass)
		}
	}
	return &Extension{opts: opts, uploadSlots: make(chan struct{}, 4)}, nil
}

func (e *Extension) Name() string                 { return "remote-content" }
func (e *Extension) Migrations() []host.Migration { return migrations() }

func (e *Extension) Register(r host.Registrar) error {
	r.GRPC(&remotecontentv1.RemoteContent_ServiceDesc, &legacyService{e: e})
	r.GRPC(&remotecontentv1.RemoteAssets_ServiceDesc, &assetService{e: e})
	r.HTTP(ContentPath+"/", http.HandlerFunc(e.serveHTTP))
	return nil
}

// Start subscribes to the expiry wake and recovers outstanding work. There is no periodic loop:
// the only timer armed is the single earliest reservation deadline.
func (e *Extension) Start(ctx context.Context, deps host.HostDeps) error {
	e.deps = deps
	e.db = db{host: deps.DB, dialect: deps.Dialect}
	sched, recoverHere := host.OwnedScheduler(deps)
	e.sched = sched
	e.cancel = sched.Subscribe(SweepPartition, func(ctx context.Context) { e.sweep(ctx) })
	if recoverHere {
		e.sweep(ctx)
	}
	return nil
}

func (e *Extension) Stop(context.Context) error {
	if e.cancel != nil {
		e.cancel()
	}
	return nil
}

func (e *Extension) nowMs() int64 { return e.deps.Clock.Now().UnixMilli() }

func (e *Extension) count(name, result string) {
	if e.deps.Metrics != nil {
		e.deps.Metrics.Inc(name, "result", result)
	}
}

// armSweep schedules the one-shot wake for a reservation deadline.
func (e *Extension) armSweep(expiresAtMs int64) {
	e.sched.Schedule(SweepPartition, time.UnixMilli(expiresAtMs).Add(CleanupGrace))
}

// sweep cleans every row past its deadline (plus grace), then re-arms for the next deadline.
// Reservations whose promotion completed before a crash are completed, not deleted.
func (e *Extension) sweep(ctx context.Context) {
	e.sweepMu.Lock()
	defer e.sweepMu.Unlock()
	failed := false
	for ctx.Err() == nil {
		rows, err := e.db.due(ctx, e.deps.Clock.Now().Add(-CleanupGrace).UnixMilli(), sweepBatch)
		if err != nil {
			failed = true
			break
		}
		progressed := false
		for i := range rows {
			if ok := e.reap(ctx, &rows[i]); ok {
				progressed = true
			} else {
				failed = true
			}
		}
		if !progressed {
			break
		}
	}
	if ctx.Err() != nil {
		return
	}
	if failed { // one-shot retry, not a poll
		e.sched.Schedule(SweepPartition, e.deps.Clock.Now().Add(sweepRetryDelay))
		return
	}
	if ms, ok, err := e.db.nextDeadline(ctx); err == nil && ok {
		e.armSweep(ms)
	}
}

func (e *Extension) reap(ctx context.Context, r *record) bool {
	b, ok := e.opts.Bindings[r.Binding]
	if !ok {
		return false // binding removed from configuration: keep the row rather than lose objects
	}
	switch r.State {
	case stateReady: // leftover staging after a crash following promotion
		if b.Store.Delete(ctx, r.StagingKey) != nil {
			return false
		}
		_, err := e.db.update(ctx, e.deps.DB.Raw(), `staging_key = ''`, nil, r.AssetID, r.Variant, stateReady)
		return err == nil
	case stateFinalizing:
		// Crash after promotion: the object is already accepted, so complete rather than delete.
		if _, err := b.Store.Stat(ctx, r.FinalKey, r.Version); err == nil {
			if _, err := e.db.update(ctx, e.deps.DB.Raw(), `state = 'ready'`, nil, r.AssetID, r.Variant, stateFinalizing); err != nil {
				return false
			}
			e.count("content.reconciled", "completed")
			return true // staging is removed on the next pass (state ready with staging_key set)
		} else if !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrVersionMismatch) {
			return false
		}
	}
	for _, k := range []string{r.StagingKey, r.FinalKey} {
		if k != "" && b.Store.Delete(ctx, k) != nil {
			return false
		}
	}
	if e.db.deleteIfState(ctx, r.AssetID, r.Variant, r.State) != nil {
		return false
	}
	e.count("content.expired", r.Kind)
	return true
}

// --- shared helpers ---

func randomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("content: no entropy: " + err.Error())
	}
	return b
}

func randomKey(prefix string) string { return prefix + "/" + hex.EncodeToString(randomBytes(16)) }

func hexSum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func tokenHash(token []byte) string { return hexSum(token) }

func tokenMatches(stored string, token []byte) bool {
	return stored != "" && subtle.ConstantTimeCompare([]byte(stored), []byte(tokenHash(token))) == 1
}

func validMime(m string) bool {
	if len(m) > maxMimeLength {
		return false
	}
	return !strings.ContainsFunc(m, func(r rune) bool { return r < 32 })
}

var safeInline = map[string]bool{
	"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true, "image/avif": true,
	"video/mp4": true, "video/webm": true, "audio/mpeg": true, "audio/ogg": true, "audio/wav": true, "audio/mp4": true,
}

// servedType returns the Content-Type to serve and whether the type is safe to render inline.
func servedType(declared string) (string, bool) {
	if declared == "" {
		return "application/octet-stream", false
	}
	media, _, err := mime.ParseMediaType(declared)
	if err != nil || !safeInline[media] {
		return "application/octet-stream", false
	}
	return declared, true
}

// storedType is the content type recorded on stored objects, so direct origin or CDN delivery
// cannot serve active content inline either.
func storedType(declared string) string { t, _ := servedType(declared); return t }
