package content

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var variantPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// serveHTTP routes the raw /content paths:
//
//	PUT|GET /content/{id}                     legacy upload (token) and download
//	PUT|GET /content/assets/{asset}/{variant} service upload capability and application download
func (e *Extension) serveHTTP(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, ContentPath+"/")
	parts := strings.Split(rest, "/")
	switch {
	case len(parts) == 1 && parts[0] != "" && parts[0] != "assets":
		switch r.Method {
		case http.MethodPut:
			e.putLegacy(w, r, parts[0])
		case http.MethodGet:
			e.getLegacy(w, r, parts[0])
		default:
			w.Header().Set("Allow", "GET, PUT")
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	case len(parts) == 3 && parts[0] == "assets":
		switch r.Method {
		case http.MethodPut:
			e.putAsset(w, r, parts[1], parts[2])
		case http.MethodGet:
			e.getAsset(w, r, parts[1], parts[2])
		default:
			w.Header().Set("Allow", "GET, PUT")
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	default:
		http.NotFound(w, r)
	}
}

func (e *Extension) getLegacy(w http.ResponseWriter, r *http.Request, idParam string) {
	id := DecodeID(idParam)
	if id == nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	rec, err := e.db.get(r.Context(), e.deps.DB.Raw(), EncodeID(id), "")
	if err != nil || rec.Kind != kindLegacy || rec.State != stateReady {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	e.serveObject(w, r, rec, "")
}

func (e *Extension) getAsset(w http.ResponseWriter, r *http.Request, assetID, variant string) {
	rec, err := e.db.get(r.Context(), e.deps.DB.Raw(), assetID, variant)
	if err != nil || rec.Kind != kindAsset || rec.State != stateReady {
		w.WriteHeader(http.StatusNotFound) // a pending asset is not resolvable
		return
	}
	class, known := e.opts.Classes[rec.Class]
	cache := class.CacheControl
	if !known {
		cache = "private, no-store"
	}
	if (!known || class.Visibility == Private) && e.opts.AuthorizeRead != nil {
		if err := e.opts.AuthorizeRead(r, rec.Class); err != nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
	}
	e.serveObject(w, r, rec, cache)
}

// serveObject streams the recorded version through its recorded binding with the Kotlin service's
// safe-type rules and hardening headers.
func (e *Extension) serveObject(w http.ResponseWriter, r *http.Request, rec *record, cacheControl string) {
	b, ok := e.opts.Bindings[rec.Binding]
	if !ok {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	rc, info, err := b.Store.Read(r.Context(), rec.FinalKey, rec.Version)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			w.WriteHeader(http.StatusNotFound)
		} else {
			w.WriteHeader(http.StatusInternalServerError)
		}
		return
	}
	defer rc.Close()
	contentType, inline := servedType(rec.MimeType)
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	if !inline {
		h.Set("Content-Disposition", "attachment; filename=content")
	}
	h.Set("Content-Type", contentType)
	h.Set("Content-Length", strconv.FormatInt(info.Size, 10))
	if cacheControl != "" {
		h.Set("Cache-Control", cacheControl)
		h.Set("ETag", `"`+rec.SHA+`"`)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
}

// putAsset accepts the bytes for a service-issued (LocalIssuer) capability into staging. It never
// finalizes: the owner must call FinalizeAsset, which verifies size and digest first.
func (e *Extension) putAsset(w http.ResponseWriter, r *http.Request, assetID, variant string) {
	if !variantPattern.MatchString(variant) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if u, err := url.PathUnescape(assetID); err == nil {
		assetID = u
	}
	token := DecodeID(r.URL.Query().Get("upload_token"))
	if len(token) != 32 {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	ctx := r.Context()
	rec, err := e.db.get(ctx, e.deps.DB.Raw(), assetID, variant)
	if err != nil {
		e.putStatus(w, err, http.StatusForbidden)
		return
	}
	if rec.Kind != kindAsset || !tokenMatches(rec.TokenHash, token) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if rec.State != stateReserved {
		w.WriteHeader(http.StatusConflict) // accepted bytes are never replaced
		return
	}
	if e.nowMs() >= rec.ExpiresAt {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if r.ContentLength > rec.DeclaredSize {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	b, err := e.binding(rec.Binding)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	select {
	case e.uploadSlots <- struct{}{}:
		defer func() { <-e.uploadSlots }()
	case <-ctx.Done():
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	body := &trackedReader{r: r.Body}
	_, err = b.Store.Put(ctx, rec.StagingKey, body, PutOptions{MaxBytes: rec.DeclaredSize, ExactSize: rec.DeclaredSize})
	switch {
	case err == nil:
		e.count("content.asset.put", "ok")
		w.WriteHeader(http.StatusOK)
	case errors.Is(err, ErrTooLarge):
		w.WriteHeader(http.StatusRequestEntityTooLarge)
	case errors.Is(err, ErrSizeMismatch), body.err != nil:
		w.WriteHeader(http.StatusBadRequest) // short or interrupted body: nothing was published
	default:
		w.WriteHeader(http.StatusInternalServerError)
	}
}

type trackedReader struct {
	r   io.Reader
	err error
}

func (t *trackedReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil && err != io.EOF {
		t.err = err
	}
	return n, err
}
