package content

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// S3Config selects an AWS S3 bucket or an S3-compatible endpoint. Leave the credentials empty to
// use the default AWS credential chain.
type S3Config struct {
	Bucket string `json:"bucket"`
	Region string `json:"region,omitempty"`
	// Endpoint is the base URL of an S3-compatible service (empty for AWS). Combine with PathStyle.
	Endpoint  string `json:"endpoint,omitempty"`
	PathStyle bool   `json:"path_style,omitempty"`
	// Prefix is prepended to every key, for example "social/".
	Prefix          string `json:"prefix,omitempty"`
	AccessKeyID     string `json:"access_key_id,omitempty"`
	SecretAccessKey string `json:"secret_access_key,omitempty"`
	SessionToken    string `json:"session_token,omitempty"`
}

// S3Store is the AWS S3 / S3-compatible BlobStore. The version of an object is its ETag, which for
// the single-part writes used here is bound to the content. Finalize copies the exact staged
// version (If-Match) to a key that is never presigned for writing, then re-checks the result.
type S3Store struct {
	client  *s3.Client
	presign *s3.PresignClient
	bucket  string
	prefix  string
}

func NewS3Store(ctx context.Context, cfg S3Config) (*S3Store, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("content: s3 bucket is required")
	}
	region := cfg.Region
	if region == "" {
		region = "us-east-1"
	}
	opts := s3.Options{
		Region:       region,
		UsePathStyle: cfg.PathStyle,
		// Many S3-compatible services reject the newer default checksum trailers.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}
	if cfg.Endpoint != "" {
		opts.BaseEndpoint = aws.String(cfg.Endpoint)
	}
	if cfg.AccessKeyID != "" {
		opts.Credentials = credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, cfg.SessionToken)
	} else {
		def, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
		if err != nil {
			return nil, err
		}
		opts.Credentials = def.Credentials
	}
	client := s3.New(opts)
	return &S3Store{client: client, presign: s3.NewPresignClient(client), bucket: cfg.Bucket, prefix: cfg.Prefix}, nil
}

func (s *S3Store) key(k string) (string, error) {
	if !ValidKey(k) {
		return "", ErrInvalidKey
	}
	return s.prefix + k, nil
}

func etagOf(e *string) string { return strings.Trim(aws.ToString(e), `"`) }

func quoteETag(v string) *string { return aws.String(`"` + v + `"`) }

func mapS3Err(err error) error {
	var re *awshttp.ResponseError
	if errors.As(err, &re) {
		switch re.HTTPStatusCode() {
		case http.StatusNotFound:
			return ErrNotFound
		case http.StatusPreconditionFailed:
			return ErrVersionMismatch
		}
	}
	var nf *s3types.NotFound
	var nk *s3types.NoSuchKey
	if errors.As(err, &nf) || errors.As(err, &nk) {
		return ErrNotFound
	}
	return err
}

func (s *S3Store) Put(ctx context.Context, key string, body io.Reader, opts PutOptions) (ObjectInfo, error) {
	k, err := s.key(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	data, err := readLimited(body, limitOf(opts)) // bounded to 16 MiB, so buffering is fine
	if err != nil {
		return ObjectInfo{}, err
	}
	if opts.ExactSize > 0 && int64(len(data)) != opts.ExactSize {
		return ObjectInfo{}, ErrSizeMismatch
	}
	in := &s3.PutObjectInput{Bucket: &s.bucket, Key: &k, Body: bytes.NewReader(data), ContentLength: aws.Int64(int64(len(data)))}
	if opts.ContentType != "" {
		in.ContentType = aws.String(opts.ContentType)
	}
	out, err := s.client.PutObject(ctx, in)
	if err != nil {
		return ObjectInfo{}, mapS3Err(err)
	}
	return ObjectInfo{Key: key, Version: etagOf(out.ETag), Size: int64(len(data))}, nil
}

func (s *S3Store) Stat(ctx context.Context, key, version string) (ObjectInfo, error) {
	k, err := s.key(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.bucket, Key: &k})
	if err != nil {
		return ObjectInfo{}, mapS3Err(err)
	}
	info := ObjectInfo{Key: key, Version: etagOf(out.ETag), Size: aws.ToInt64(out.ContentLength)}
	if version != "" && version != info.Version {
		return ObjectInfo{}, ErrVersionMismatch
	}
	return info, nil
}

func (s *S3Store) Read(ctx context.Context, key, version string) (io.ReadCloser, ObjectInfo, error) {
	k, err := s.key(key)
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	in := &s3.GetObjectInput{Bucket: &s.bucket, Key: &k}
	if version != "" {
		in.IfMatch = quoteETag(version)
	}
	out, err := s.client.GetObject(ctx, in)
	if err != nil {
		return nil, ObjectInfo{}, mapS3Err(err)
	}
	info := ObjectInfo{Key: key, Version: etagOf(out.ETag), Size: aws.ToInt64(out.ContentLength)}
	if version != "" && version != info.Version {
		out.Body.Close()
		return nil, ObjectInfo{}, ErrVersionMismatch
	}
	return out.Body, info, nil
}

func (s *S3Store) Finalize(ctx context.Context, req FinalizeRequest) (ObjectInfo, error) {
	if req.SrcVersion == "" {
		return ObjectInfo{}, ErrInvalidKey
	}
	src, err := s.key(req.Src)
	if err != nil {
		return ObjectInfo{}, err
	}
	dst, err := s.key(req.Dst)
	if err != nil {
		return ObjectInfo{}, err
	}
	if _, err := s.Stat(ctx, req.Src, req.SrcVersion); err != nil {
		if existing, serr := s.Stat(ctx, req.Dst, req.SrcVersion); errors.Is(err, ErrNotFound) && serr == nil {
			return existing, nil // already promoted and staging already removed
		}
		return ObjectInfo{}, err
	}
	if existing, err := s.Stat(ctx, req.Dst, ""); err == nil {
		if existing.Version == req.SrcVersion {
			return existing, nil
		}
		return ObjectInfo{}, ErrExists
	} else if !errors.Is(err, ErrNotFound) {
		return ObjectInfo{}, err
	}
	in := &s3.CopyObjectInput{
		Bucket:            &s.bucket,
		Key:               &dst,
		CopySource:        aws.String(s.bucket + "/" + escapeKey(src)),
		CopySourceIfMatch: quoteETag(req.SrcVersion),
	}
	if req.ContentType != "" {
		in.ContentType = aws.String(req.ContentType)
		in.MetadataDirective = s3types.MetadataDirectiveReplace
	}
	if _, err := s.client.CopyObject(ctx, in); err != nil {
		return ObjectInfo{}, mapS3Err(err)
	}
	info, err := s.Stat(ctx, req.Dst, req.SrcVersion)
	if err != nil { // the copy does not hold the verified version
		_ = s.Delete(ctx, req.Dst)
		return ObjectInfo{}, err
	}
	return info, nil
}

func (s *S3Store) Delete(ctx context.Context, key string) error {
	k, err := s.key(key)
	if err != nil {
		return err
	}
	_, err = s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &k})
	if err = mapS3Err(err); errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// PresignPut mints a PUT URL for exactly size bytes that expires after ttl. The Content-Length is
// part of the signature, so the object store itself rejects any other body length.
func (s *S3Store) PresignPut(ctx context.Context, key string, size int64, ttl time.Duration) (PresignedPut, error) {
	k, err := s.key(key)
	if err != nil {
		return PresignedPut{}, err
	}
	req, err := s.presign.PresignPutObject(ctx, &s3.PutObjectInput{Bucket: &s.bucket, Key: &k, ContentLength: aws.Int64(size)}, s3.WithPresignExpires(ttl))
	if err != nil {
		return PresignedPut{}, fmt.Errorf("content: presign failed: %w", errors.New("signing error"))
	}
	headers := map[string]string{}
	for name, values := range req.SignedHeader {
		lower := strings.ToLower(name)
		if lower == "host" || lower == "content-length" {
			continue // set by the HTTP client from the URL and the body
		}
		headers[name] = strings.Join(values, ",")
	}
	return PresignedPut{URL: req.URL, Method: req.Method, Headers: headers}, nil
}

func escapeKey(k string) string { return strings.ReplaceAll(url.PathEscape(k), "%2F", "/") }
