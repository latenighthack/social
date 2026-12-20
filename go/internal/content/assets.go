package content

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"

	remotecontentv1 "github.com/latenighthack/social/go/gen/remotecontent/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// assetService is the reserve -> upload -> finalize -> resolve lifecycle.
type assetService struct {
	remotecontentv1.UnimplementedRemoteAssetsServer
	e *Extension
}

func (s *assetService) ReserveAsset(ctx context.Context, req *remotecontentv1.ReserveAssetRequest) (*remotecontentv1.ReserveAssetResponse, error) {
	e := s.e
	className := req.GetMediaClass()
	if className == "" {
		className = e.opts.DefaultClass
	}
	class, ok := e.opts.Classes[className]
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "unknown media class")
	}
	variant := req.GetVariant()
	if variant == "" {
		variant = "original"
	}
	if !variantPattern.MatchString(variant) {
		return nil, status.Error(codes.InvalidArgument, "invalid variant")
	}
	if !validMime(req.GetMimeType()) {
		return nil, status.Error(codes.InvalidArgument, "invalid MIME type")
	}
	size := req.GetSizeBytes()
	if size <= 0 || size > class.MaxBytes {
		return nil, status.Error(codes.InvalidArgument, "size_bytes is outside the allowed range")
	}
	if n := len(req.GetSha256()); n != 0 && n != sha256.Size {
		return nil, status.Error(codes.InvalidArgument, "sha256 must be 32 bytes")
	}
	assetID := req.GetAssetId()
	var commitment string
	if assetID != "" {
		c, err := e.requireAssetSecret(ctx, assetID, req.GetUploadSecret())
		if err != nil {
			return nil, err
		}
		commitment = c
	} else {
		if len(req.GetUploadCommitment()) != sha256.Size {
			return nil, status.Error(codes.InvalidArgument, "upload_commitment must be 32 bytes")
		}
		commitment = hex.EncodeToString(req.GetUploadCommitment())
		assetID = EncodeID(randomBytes(24))
	}
	b, err := e.binding(class.Writer)
	if err != nil {
		return nil, err
	}
	now := e.deps.Clock.Now()
	ttl := class.ReservationTTL
	rec := &record{
		AssetID: assetID, Variant: variant, Kind: kindAsset, Class: className, State: stateReserved,
		Binding: class.Writer, StagingKey: randomKey("staging"), FinalKey: randomKey("blobs"),
		MimeType: req.GetMimeType(), DeclaredSize: size, ExpectedSHA: hex.EncodeToString(req.GetSha256()),
		ExpiresAt: now.Add(ttl).UnixMilli(), CreatedAt: now.UnixMilli(), UploadCommitment: commitment,
	}
	if len(req.GetSha256()) == 0 {
		rec.ExpectedSHA = ""
	}
	token := randomBytes(32)
	up, err := class.Issuer.Issue(ctx, UploadRequest{
		AssetID: assetID, Variant: variant, Key: rec.StagingKey, Store: b.Store, Size: size,
		Now: now, ExpiresAt: now.Add(ttl), Token: token,
	})
	if err != nil {
		return nil, errInternal
	}
	if class.Issuer.UsesToken() {
		rec.TokenHash = tokenHash(token)
	}
	if err := e.reserveRow(ctx, rec, size, req.GetAssetId() != ""); err != nil {
		if errors.Is(err, errQuota) {
			return nil, status.Error(codes.ResourceExhausted, errQuota.Error())
		}
		if _, isStatus := status.FromError(err); isStatus && status.Code(err) != codes.Unknown {
			return nil, err
		}
		return nil, errInternal
	}
	e.count("content.asset.reserve", className)
	resp := &remotecontentv1.UploadCapability{Url: up.URL, Method: up.Method, ExpiresAtMillis: rec.ExpiresAt, MaxBytes: size}
	for k, v := range up.Headers {
		resp.Headers = append(resp.Headers, &remotecontentv1.UploadHeader{Name: k, Value: v})
	}
	return &remotecontentv1.ReserveAssetResponse{AssetId: assetID, Variant: variant, Upload: resp}, nil
}

// errAssetNotFound is the one answer for an unknown asset and for a missing or wrong upload secret,
// so a caller without the secret learns nothing about the asset.
var errAssetNotFound = status.Error(codes.NotFound, "asset not found")

// uploadCommitmentLabel domain-separates the commitment to an asset's upload secret.
const uploadCommitmentLabel = "social.remote-content.upload-secret.v1"

// uploadCommitment is the hex commitment stored for a 32-byte upload secret, or "" for any other
// length (which never matches a stored commitment).
func uploadCommitment(secret []byte) string {
	if len(secret) != sha256.Size {
		return ""
	}
	h := sha256.New()
	h.Write([]byte(uploadCommitmentLabel))
	h.Write(secret)
	return hex.EncodeToString(h.Sum(nil))
}

// secretMatches compares in constant time; an empty stored commitment (a row written before
// commitments existed) or a malformed secret never matches.
func secretMatches(stored, given string) bool {
	return stored != "" && given != "" && subtle.ConstantTimeCompare([]byte(stored), []byte(given)) == 1
}

// requireAssetSecret proves the caller holds the asset's upload secret and returns the stored
// commitment, which further variants of the asset share.
func (e *Extension) requireAssetSecret(ctx context.Context, assetID string, secret []byte) (string, error) {
	given := uploadCommitment(secret)
	var stored string
	err := e.deps.DB.Raw().QueryRowContext(ctx, e.db.rebind(`SELECT upload_commitment FROM content_objects WHERE asset_id = ? AND kind = 'asset' LIMIT 1`), assetID).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !secretMatches(stored, given)) {
		return "", errAssetNotFound
	}
	if err != nil {
		return "", errInternal
	}
	return stored, nil
}

// load reads an asset variant. With prove set, secret must match the asset's upload commitment;
// resolve skips the proof because the download side is opaque-locator based.
func (s *assetService) load(ctx context.Context, assetID, variant string, secret []byte, prove bool) (*record, error) {
	e := s.e
	if variant == "" {
		variant = "original"
	}
	given := uploadCommitment(secret)
	rec, err := e.db.get(ctx, e.deps.DB.Raw(), assetID, variant)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, errAssetNotFound
		}
		return nil, errInternal
	}
	if rec.Kind != kindAsset || (prove && !secretMatches(rec.UploadCommitment, given)) {
		return nil, errAssetNotFound
	}
	return rec, nil
}

func (s *assetService) FinalizeAsset(ctx context.Context, req *remotecontentv1.FinalizeAssetRequest) (*remotecontentv1.FinalizeAssetResponse, error) {
	e := s.e
	rec, err := s.load(ctx, req.GetAssetId(), req.GetVariant(), req.GetUploadSecret(), true)
	if err != nil {
		return nil, err
	}
	if n := len(req.GetSha256()); n != 0 && n != sha256.Size {
		return nil, status.Error(codes.InvalidArgument, "sha256 must be 32 bytes")
	}
	given := hex.EncodeToString(req.GetSha256())
	switch rec.State {
	case stateReady:
		if given != "" && given != rec.SHA {
			return nil, status.Error(codes.FailedPrecondition, "asset was finalized with a different digest")
		}
	case stateFinalizing:
		if given != "" && given != rec.SHA {
			return nil, status.Error(codes.InvalidArgument, "digest mismatch")
		}
		if rec, err = e.resume(ctx, rec); err != nil {
			return nil, err
		}
	default:
		if rec, err = s.verifyAndPromote(ctx, rec, given); err != nil {
			return nil, err
		}
	}
	e.count("content.asset.finalize", "ok")
	sum, _ := hex.DecodeString(rec.SHA)
	return &remotecontentv1.FinalizeAssetResponse{AssetId: rec.AssetID, Variant: rec.Variant, SizeBytes: rec.Size, Sha256: sum}, nil
}

// verifyAndPromote checks the staged bytes against the declared size and the digest bound at
// reserve or finalize, then pins that exact version. A mismatch leaves the reservation open so the
// client can upload again before the deadline.
func (s *assetService) verifyAndPromote(ctx context.Context, rec *record, given string) (*record, error) {
	e := s.e
	if e.nowMs() >= rec.ExpiresAt {
		return nil, status.Error(codes.FailedPrecondition, "reservation expired")
	}
	want := rec.ExpectedSHA
	if given != "" {
		if want != "" && want != given {
			return nil, status.Error(codes.InvalidArgument, "digest differs from the one bound at reserve")
		}
		want = given
	}
	if want == "" {
		return nil, status.Error(codes.InvalidArgument, "a sha256 must be bound at reserve or finalize")
	}
	b, err := e.binding(rec.Binding)
	if err != nil {
		return nil, err
	}
	info, err := b.Store.Stat(ctx, rec.StagingKey, "")
	if errors.Is(err, ErrNotFound) {
		return nil, status.Error(codes.FailedPrecondition, "upload is not complete")
	} else if err != nil {
		return nil, errInternal
	}
	if info.Size != rec.DeclaredSize {
		return nil, status.Error(codes.InvalidArgument, "uploaded size differs from the reserved size")
	}
	rc, read, err := b.Store.Read(ctx, rec.StagingKey, info.Version) // hash exactly the pinned version
	if err != nil {
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrVersionMismatch) {
			return nil, status.Error(codes.FailedPrecondition, "upload changed during verification")
		}
		return nil, errInternal
	}
	defer rc.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(rc, rec.DeclaredSize+1))
	if err != nil {
		return nil, errInternal
	}
	if n != rec.DeclaredSize {
		return nil, status.Error(codes.InvalidArgument, "uploaded size differs from the reserved size")
	}
	if hex.EncodeToString(h.Sum(nil)) != want {
		return nil, status.Error(codes.InvalidArgument, "digest mismatch")
	}
	return e.promote(ctx, rec, read.Version, n, want)
}

func (s *assetService) ResolveAsset(ctx context.Context, req *remotecontentv1.ResolveAssetRequest) (*remotecontentv1.ResolveAssetResponse, error) {
	e := s.e
	rec, err := s.load(ctx, req.GetAssetId(), req.GetVariant(), nil, false)
	if err != nil {
		return nil, err
	}
	if rec.State != stateReady {
		return nil, errAssetNotFound // pending assets never resolve
	}
	b, err := e.binding(rec.Binding)
	if err != nil {
		return nil, err
	}
	d, err := b.Delivery.Resolve(ctx, DeliveryAsset{AssetID: rec.AssetID, Variant: rec.Variant, Binding: rec.Binding,
		Key: rec.FinalKey, Version: rec.Version, MimeType: rec.MimeType, Size: rec.Size})
	if err != nil {
		return nil, errInternal
	}
	sum, _ := hex.DecodeString(rec.SHA)
	out := &remotecontentv1.ResolveAssetResponse{Url: d.URL, MimeType: rec.MimeType, SizeBytes: rec.Size, Sha256: sum}
	if !d.ExpiresAt.IsZero() {
		out.ExpiresAtMillis = d.ExpiresAt.UnixMilli()
	}
	return out, nil
}
