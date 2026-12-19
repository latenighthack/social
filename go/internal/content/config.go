package content

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

// Config is the declarative, JSON-friendly shape of the extension. Backends, upload mechanisms and
// delivery are selected independently: a backend is a store plus how its finalized assets are
// fetched, and each media class picks which backend receives new uploads and how clients upload.
//
//	{
//	  "public_base_url": "https://social.example.com",
//	  "default_class": "avatar",
//	  "legacy": {"backend": "disk"},
//	  "backends": {
//	    "disk": {"type": "filesystem", "path": "/var/lib/social/content"},
//	    "media": {
//	      "type": "s3",
//	      "s3": {"bucket": "media", "region": "us-east-1", "prefix": "social/"},
//	      "delivery": {"type": "cloudfront_signed", "base_url": "https://cdn.example.com",
//	                   "key_pair_id": "K123", "private_key_file": "/run/secrets/cf.pem", "ttl": "10m"}
//	    }
//	  },
//	  "classes": {
//	    "avatar":   {"backend": "media", "upload": "presigned", "visibility": "private", "reservation_ttl": "15m"},
//	    "postcard": {"backend": "disk",  "upload": "local",     "visibility": "private"}
//	  }
//	}
//
// To move new uploads to another backend, change the class's backend and keep the old backend
// listed: existing assets keep resolving through the binding recorded with them.
type Config struct {
	PublicBaseURL string                   `json:"public_base_url"`
	DefaultClass  string                   `json:"default_class,omitempty"`
	Legacy        LegacyConfig             `json:"legacy"`
	Backends      map[string]BackendConfig `json:"backends"`
	Classes       map[string]ClassConfig   `json:"classes"`
	Quota         QuotaConfig              `json:"quota,omitempty"`
}

type LegacyConfig struct {
	Backend        string `json:"backend"`
	MaxUploadBytes int64  `json:"max_upload_bytes,omitempty"`
}

type QuotaConfig struct {
	MaxStoredBytes int64 `json:"max_stored_bytes,omitempty"`
	MaxCount       int   `json:"max_count,omitempty"`
}

// BackendConfig is one binding. Type is "filesystem" (Path) or "s3" (S3, which also covers
// S3-compatible endpoints through endpoint plus path_style).
type BackendConfig struct {
	Type     string         `json:"type"`
	Path     string         `json:"path,omitempty"`
	S3       *S3Config      `json:"s3,omitempty"`
	Delivery DeliveryConfig `json:"delivery,omitempty"`
}

// DeliveryConfig selects the DeliveryResolver. Type is "app" (default), "origin" or "cdn"
// (base_url, optional path_prefix; unsigned) or "cloudfront_signed" (base_url, key_pair_id,
// private_key_pem or private_key_file, ttl).
type DeliveryConfig struct {
	Type           string `json:"type,omitempty"`
	BaseURL        string `json:"base_url,omitempty"`
	PathPrefix     string `json:"path_prefix,omitempty"`
	KeyPairID      string `json:"key_pair_id,omitempty"`
	PrivateKeyPEM  string `json:"private_key_pem,omitempty"`
	PrivateKeyFile string `json:"private_key_file,omitempty"`
	TTL            string `json:"ttl,omitempty"`
}

// ClassConfig is the policy of one media class. Upload is "local" (default) or "presigned".
type ClassConfig struct {
	Backend        string     `json:"backend"`
	Upload         string     `json:"upload,omitempty"`
	Visibility     Visibility `json:"visibility,omitempty"`
	CacheControl   string     `json:"cache_control,omitempty"`
	MaxBytes       int64      `json:"max_bytes,omitempty"`
	ReservationTTL string     `json:"reservation_ttl,omitempty"`
}

// NewFromConfig builds the adapters named by cfg. clock is used for signed delivery URLs.
func NewFromConfig(ctx context.Context, cfg Config, clock interface{ Now() time.Time }, base Options) (*Extension, error) {
	opts := base
	opts.DefaultClass = cfg.DefaultClass
	opts.Bindings = map[string]Binding{}
	opts.Classes = map[string]Class{}
	opts.Legacy = LegacyOptions{Writer: cfg.Legacy.Backend, BaseURL: cfg.PublicBaseURL, MaxUploadBytes: cfg.Legacy.MaxUploadBytes}
	opts.Quota = Quota{MaxStoredBytes: cfg.Quota.MaxStoredBytes, MaxCount: cfg.Quota.MaxCount}
	for name, bc := range cfg.Backends {
		var store BlobStore
		var err error
		switch bc.Type {
		case "filesystem":
			store, err = NewFileStore(bc.Path)
		case "s3":
			if bc.S3 == nil {
				return nil, fmt.Errorf("content: backend %q needs an s3 section", name)
			}
			store, err = NewS3Store(ctx, *bc.S3)
		default:
			return nil, fmt.Errorf("content: backend %q has unknown type %q", name, bc.Type)
		}
		if err != nil {
			return nil, fmt.Errorf("content: backend %q: %w", name, err)
		}
		d, err := buildDelivery(bc.Delivery, cfg.PublicBaseURL, clock)
		if err != nil {
			return nil, fmt.Errorf("content: backend %q delivery: %w", name, err)
		}
		opts.Bindings[name] = Binding{Store: store, Delivery: d}
	}
	for name, cc := range cfg.Classes {
		c := Class{Writer: cc.Backend, Visibility: cc.Visibility, CacheControl: cc.CacheControl, MaxBytes: cc.MaxBytes}
		switch cc.Upload {
		case "", "local":
			c.Issuer = LocalIssuer{BaseURL: cfg.PublicBaseURL}
		case "presigned":
			c.Issuer = PresignedIssuer{}
		default:
			return nil, fmt.Errorf("content: class %q has unknown upload mechanism %q", name, cc.Upload)
		}
		if cc.ReservationTTL != "" {
			ttl, err := time.ParseDuration(cc.ReservationTTL)
			if err != nil {
				return nil, fmt.Errorf("content: class %q reservation_ttl: %w", name, err)
			}
			c.ReservationTTL = ttl
		}
		opts.Classes[name] = c
	}
	return New(opts)
}

func buildDelivery(dc DeliveryConfig, publicBase string, clock interface{ Now() time.Time }) (DeliveryResolver, error) {
	switch dc.Type {
	case "", "app":
		return AppDelivery{BaseURL: publicBase}, nil
	case "origin", "cdn":
		if dc.BaseURL == "" {
			return nil, errors.New("base_url is required")
		}
		return BaseURLDelivery{BaseURL: dc.BaseURL, PathPrefix: dc.PathPrefix}, nil
	case "cloudfront_signed":
		pem := []byte(dc.PrivateKeyPEM)
		if dc.PrivateKeyFile != "" {
			b, err := os.ReadFile(dc.PrivateKeyFile)
			if err != nil {
				return nil, errors.New("cannot read private_key_file")
			}
			pem = b
		}
		ttl, err := time.ParseDuration(dc.TTL)
		if err != nil {
			return nil, fmt.Errorf("ttl: %w", err)
		}
		return NewCloudFrontSigned(dc.BaseURL, dc.PathPrefix, dc.KeyPairID, pem, ttl, clock)
	default:
		return nil, fmt.Errorf("unknown delivery type %q", dc.Type)
	}
}
