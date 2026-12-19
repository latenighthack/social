package content

import (
	"context"
	"errors"

	"github.com/latenighthack/social/go/internal/host"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var errInternal = status.Error(codes.Internal, "content storage error")

func (e *Extension) owner(ctx context.Context) string {
	if e.opts.Owner == nil {
		return ""
	}
	return e.opts.Owner(ctx)
}

func (e *Extension) binding(name string) (Binding, error) {
	b, ok := e.opts.Bindings[name]
	if !ok {
		return Binding{}, status.Error(codes.FailedPrecondition, "storage binding is not available")
	}
	return b, nil
}

// reserveRow inserts a reservation under the shared quota, then arms its one-shot expiry.
func (e *Extension) reserveRow(ctx context.Context, r *record, reserveBytes int64, requireNew bool) error {
	err := e.deps.DB.InTx(ctx, func(tx host.Tx) error {
		if requireNew {
			if _, err := e.db.get(ctx, tx, r.AssetID, r.Variant); err == nil {
				return status.Error(codes.AlreadyExists, "variant already reserved")
			} else if !errors.Is(err, ErrNotFound) {
				return err
			}
		}
		n, used, err := e.db.usage(ctx, tx, e.nowMs())
		if err != nil {
			return err
		}
		if n+1 > e.opts.Quota.MaxCount || used+reserveBytes > e.opts.Quota.MaxStoredBytes {
			return errQuota
		}
		return e.db.insert(ctx, tx, r)
	})
	if err != nil {
		return err
	}
	e.armSweep(r.ExpiresAt)
	return nil
}

// promote records the verified version (state finalizing), then completes promotion. Recording
// before the copy is what lets a crash after promotion be reconciled instead of deleted.
func (e *Extension) promote(ctx context.Context, r *record, version string, size int64, sha string) (*record, error) {
	raw := e.deps.DB.Raw()
	if _, err := e.db.update(ctx, raw, `state = 'finalizing', object_version = ?, size = ?, sha256 = ?`,
		[]any{version, size, sha}, r.AssetID, r.Variant, stateReserved); err != nil {
		return nil, errInternal
	}
	cur, err := e.db.get(ctx, raw, r.AssetID, r.Variant)
	if err != nil {
		return nil, errInternal
	}
	return e.resume(ctx, cur)
}

// resume completes a record that is ready or finalizing. It is idempotent and safe to retry
// after a crash at any point.
func (e *Extension) resume(ctx context.Context, r *record) (*record, error) {
	if r.State == stateReady {
		return r, nil
	}
	if r.State != stateFinalizing {
		return nil, status.Error(codes.FailedPrecondition, "asset is not finalizing")
	}
	b, err := e.binding(r.Binding)
	if err != nil {
		return nil, err
	}
	raw := e.deps.DB.Raw()
	if _, err := b.Store.Stat(ctx, r.FinalKey, r.Version); err != nil {
		if !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrVersionMismatch) {
			return nil, errInternal
		}
		_, err := b.Store.Finalize(ctx, FinalizeRequest{Src: r.StagingKey, SrcVersion: r.Version, Dst: r.FinalKey, ContentType: storedType(r.MimeType)})
		switch {
		case err == nil:
		case errors.Is(err, ErrNotFound), errors.Is(err, ErrVersionMismatch):
			// The staged bytes changed after verification: reopen the reservation for a new upload.
			_, _ = e.db.update(ctx, raw, `state = 'reserved', object_version = '', size = 0, sha256 = ''`, nil, r.AssetID, r.Variant, stateFinalizing)
			return nil, status.Error(codes.FailedPrecondition, "upload changed during finalization; upload again and finalize")
		default:
			return nil, errInternal
		}
	}
	if _, err := e.db.update(ctx, raw, `state = 'ready'`, nil, r.AssetID, r.Variant, stateFinalizing); err != nil {
		return nil, errInternal
	}
	// Staging removal is best effort; the expiry sweep retries it from the persisted staging key.
	if b.Store.Delete(ctx, r.StagingKey) == nil {
		_, _ = e.db.update(ctx, raw, `staging_key = ''`, nil, r.AssetID, r.Variant, stateReady)
	}
	out, err := e.db.get(ctx, raw, r.AssetID, r.Variant)
	if err != nil {
		return nil, errInternal
	}
	return out, nil
}
