package content

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" //nolint:gosec // CloudFront canned-policy signatures are RSA-SHA1 by specification.
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"
)

// DeliveryAsset is the recorded identity of one finalized variant, as handed to a resolver.
type DeliveryAsset struct {
	AssetID, Variant string
	Binding          string
	Key              string // final object key inside the binding's store
	Version          string
	MimeType         string
	Size             int64
}

// Delivery is a resolved fetch URL. A zero ExpiresAt means it does not expire.
type Delivery struct {
	URL       string
	ExpiresAt time.Time
}

// DeliveryResolver maps a logical asset variant to the URL clients fetch it from.
type DeliveryResolver interface {
	Resolve(ctx context.Context, a DeliveryAsset) (Delivery, error)
	// Unauthenticated reports whether the URL reaches bytes without passing through the
	// application or carrying a signature. Private media classes reject such resolvers so direct
	// origin or CDN access cannot bypass policy.
	Unauthenticated() bool
}

// AppDelivery returns the stable application URL; the service serves the bytes.
type AppDelivery struct{ BaseURL string }

func (d AppDelivery) Resolve(_ context.Context, a DeliveryAsset) (Delivery, error) {
	return Delivery{URL: joinBase(d.BaseURL, AssetPath(a.AssetID, a.Variant))}, nil
}
func (AppDelivery) Unauthenticated() bool { return false }

// BaseURLDelivery maps the object key under a fixed base URL. It covers both a direct origin URL
// (for example https://bucket.s3.amazonaws.com) and an unsigned CDN base URL
// (for example https://media.example.com). PathPrefix is inserted before the key, for a store whose
// keys live under a prefix that the base URL does not already include.
type BaseURLDelivery struct{ BaseURL, PathPrefix string }

func (d BaseURLDelivery) Resolve(_ context.Context, a DeliveryAsset) (Delivery, error) {
	if strings.TrimSpace(d.BaseURL) == "" {
		return Delivery{}, errors.New("content: delivery base URL is not configured")
	}
	return Delivery{URL: strings.TrimRight(d.BaseURL, "/") + "/" + d.PathPrefix + a.Key}, nil
}
func (BaseURLDelivery) Unauthenticated() bool { return true }

// CloudFrontSigned returns CloudFront canned-policy signed URLs that expire after TTL. The private
// key is an RSA key (PKCS#1 or PKCS#8 PEM) whose public half is registered with the distribution.
type CloudFrontSigned struct {
	BaseURL, PathPrefix string
	KeyPairID           string
	TTL                 time.Duration
	Clock               interface{ Now() time.Time }
	key                 *rsa.PrivateKey
}

func NewCloudFrontSigned(baseURL, pathPrefix, keyPairID string, privateKeyPEM []byte, ttl time.Duration, clock interface{ Now() time.Time }) (*CloudFrontSigned, error) {
	block, _ := pem.Decode(privateKeyPEM)
	if block == nil {
		return nil, errors.New("content: cloudfront private key is not PEM")
	}
	var key *rsa.PrivateKey
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		key = k
	} else if k8, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rk, ok := k8.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("content: cloudfront key must be RSA")
		}
		key = rk
	} else {
		return nil, errors.New("content: cannot parse cloudfront private key")
	}
	if keyPairID == "" || baseURL == "" || ttl <= 0 || clock == nil {
		return nil, errors.New("content: cloudfront base URL, key pair id, ttl and clock are required")
	}
	return &CloudFrontSigned{BaseURL: baseURL, PathPrefix: pathPrefix, KeyPairID: keyPairID, TTL: ttl, Clock: clock, key: key}, nil
}

func (d *CloudFrontSigned) Resolve(_ context.Context, a DeliveryAsset) (Delivery, error) {
	expires := d.Clock.Now().Add(d.TTL)
	resource := strings.TrimRight(d.BaseURL, "/") + "/" + d.PathPrefix + a.Key
	policy := fmt.Sprintf(`{"Statement":[{"Resource":%q,"Condition":{"DateLessThan":{"AWS:EpochTime":%d}}}]}`, resource, expires.Unix())
	sum := sha1.Sum([]byte(policy)) //nolint:gosec
	sig, err := rsa.SignPKCS1v15(rand.Reader, d.key, crypto.SHA1, sum[:])
	if err != nil {
		return Delivery{}, errors.New("content: cannot sign delivery URL")
	}
	enc := strings.NewReplacer("+", "-", "=", "_", "/", "~").Replace(base64.StdEncoding.EncodeToString(sig))
	return Delivery{URL: fmt.Sprintf("%s?Expires=%d&Signature=%s&Key-Pair-Id=%s", resource, expires.Unix(), enc, d.KeyPairID), ExpiresAt: expires}, nil
}
func (*CloudFrontSigned) Unauthenticated() bool { return false }
