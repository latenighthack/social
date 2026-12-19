package content

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	remotecontentv1 "github.com/latenighthack/social/go/gen/remotecontent/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// legacyService is the original RemoteContent.CreateContent RPC.
type legacyService struct {
	remotecontentv1.UnimplementedRemoteContentServer
	e *Extension
}

func (e *Extension) admit() bool {
	e.budgetMu.Lock()
	defer e.budgetMu.Unlock()
	now := e.deps.Clock.Now()
	if e.budgetStart.IsZero() || now.Sub(e.budgetStart) >= time.Minute {
		e.budgetStart, e.budgetLeft = now, legacyBudgetRate
	}
	if e.budgetLeft <= 0 {
		return false
	}
	e.budgetLeft--
	return true
}

func (e *Extension) legacyURL(id []byte) string {
	return joinBase(e.opts.Legacy.BaseURL, ContentPath+"/"+EncodeID(id))
}

func (s *legacyService) CreateContent(ctx context.Context, req *remotecontentv1.CreateContentRequest) (*remotecontentv1.CreateContentResponse, error) {
	e := s.e
	mimeType := req.GetMimeType()
	if !validMime(mimeType) {
		return nil, status.Error(codes.InvalidArgument, "invalid MIME type")
	}
	if !e.admit() {
		return nil, status.Error(codes.ResourceExhausted, "content reservation budget exhausted; retry later")
	}
	id, token := randomBytes(16), randomBytes(32)
	now := e.nowMs()
	r := &record{
		AssetID: EncodeID(id), Kind: kindLegacy, Class: legacyClass, Owner: e.owner(ctx), State: stateReserved,
		Binding: e.opts.Legacy.Writer, StagingKey: randomKey("staging"), FinalKey: randomKey("blobs"),
		MimeType: strings.TrimSpace(mimeType), DeclaredSize: MaxObjectBytes, TokenHash: tokenHash(token),
		ExpiresAt: now + legacyTTL.Milliseconds(), CreatedAt: now,
	}
	if err := e.reserveRow(ctx, r, MaxObjectBytes, false); err != nil {
		if errors.Is(err, errQuota) {
			return nil, status.Error(codes.ResourceExhausted, errQuota.Error())
		}
		return nil, errInternal
	}
	e.count("content.legacy.create", "ok")
	return &remotecontentv1.CreateContentResponse{
		ContentId:   &remotecontentv1.ContentId{RawValue: id},
		UploadUrl:   e.legacyURL(id) + "?upload_token=" + EncodeID(token),
		DownloadUrl: e.legacyURL(id),
	}, nil
}

// putLegacy implements PUT /content/{id}?upload_token=... with the Kotlin status semantics:
// 400 bad id, 403 missing/wrong/expired capability, 413 too large, 409 different bytes after
// publication, 200 on first publication and on an identical retry.
func (e *Extension) putLegacy(w http.ResponseWriter, r *http.Request, idParam string) {
	id := DecodeID(idParam)
	if id == nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	token := DecodeID(r.URL.Query().Get("upload_token"))
	if len(token) != 32 {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	limit := e.opts.Legacy.MaxUploadBytes
	if r.ContentLength > limit {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	ctx := r.Context()
	rec, err := e.db.get(ctx, e.deps.DB.Raw(), EncodeID(id), "")
	if err != nil {
		e.putStatus(w, err, http.StatusForbidden)
		return
	}
	if rec.Kind != kindLegacy || !tokenMatches(rec.TokenHash, token) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if rec.State == stateReserved && e.nowMs() >= rec.ExpiresAt {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	select {
	case e.uploadSlots <- struct{}{}:
		defer func() { <-e.uploadSlots }()
	case <-ctx.Done():
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	data, err := readLimited(r.Body, limit)
	if errors.Is(err, ErrTooLarge) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	} else if err != nil {
		w.WriteHeader(http.StatusBadRequest) // interrupted body: nothing was stored
		return
	}
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])

	if rec.State != stateReady {
		b, err := e.binding(rec.Binding)
		if err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if rec.State == stateReserved {
			info, err := b.Store.Put(ctx, rec.StagingKey, bytes.NewReader(data), PutOptions{MaxBytes: limit, ExactSize: int64(len(data)), ContentType: storedType(rec.MimeType)})
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			rec, err = e.promote(ctx, rec, info.Version, info.Size, sha)
		} else {
			rec, err = e.resume(ctx, rec)
		}
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}
	if rec.SHA != sha {
		w.WriteHeader(http.StatusConflict) // published bytes are never replaced
		return
	}
	e.count("content.legacy.put", "ok")
	w.WriteHeader(http.StatusOK)
}

func (e *Extension) putStatus(w http.ResponseWriter, err error, notFound int) {
	if errors.Is(err, ErrNotFound) {
		w.WriteHeader(notFound)
		return
	}
	w.WriteHeader(http.StatusInternalServerError)
}
