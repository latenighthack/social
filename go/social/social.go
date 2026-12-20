// Package social is the public entry point for composing Social into a Lockers Go host.
// Consumers (slowpostd, socialtestd) select features with Config and register the returned
// extensions before host.Open:
//
//	exts, err := social.Extensions(ctx, social.Config{Content: &social.ContentConfig{...}})
//	for _, e := range exts { host.Register(e) }
//
// Only configured features are returned, plus Social's owner-only read policy (AccessPolicy), which
// is always registered. Rooms Join is custodial (the server holds group keys) and must stay unset in
// Slowpost deployments.
package social

import (
	"context"
	"errors"
	"time"

	"github.com/latenighthack/lockers/go/lockers"
	"github.com/latenighthack/social/go/internal/content"
	"github.com/latenighthack/social/go/internal/login"
	"github.com/latenighthack/social/go/internal/login/passkey"
	"github.com/latenighthack/social/go/internal/login/phone"
	"github.com/latenighthack/social/go/internal/rooms"
)

// Content adapter contracts and configuration, re-exported for consumers.
type (
	ContentConfig       = content.Config
	ContentOptions      = content.Options
	ContentBinding      = content.Binding
	ContentClass        = content.Class
	BlobStore           = content.BlobStore
	UploadIssuer        = content.UploadIssuer
	DeliveryResolver    = content.DeliveryResolver
	ContentVisibility   = content.Visibility
	ContentBackend      = content.BackendConfig
	ContentDelivery     = content.DeliveryConfig
	ContentClassConfig  = content.ClassConfig
	ContentLegacyConfig = content.LegacyConfig
	RoomsConfig         = rooms.Config
)

// Login (login.v2) configuration and provider contracts, re-exported for consumers.
type (
	LoginConfig        = login.Config
	LoginOIDCConfig    = login.OIDCConfig
	LoginPhoneConfig   = login.PhoneConfig
	LoginPasskeyConfig = passkey.Config
	// SmsSender delivers phone codes. The body holds the code; implementations must not log it.
	SmsSender = phone.Sender
)

// Login configuration from LOGIN_* environment variables, and the SMS senders.
var (
	LoginConfigFromEnv = login.ConfigFromEnv
	// NewTwilioSmsSender sends through Twilio's Messages API.
	NewTwilioSmsSender = phone.NewTwilio
	// NewDevSmsSink keeps codes in memory; login accepts it only in development mode.
	NewDevSmsSink = phone.NewDevSink
)

// Content blob stores, for programmatic composition through ContentOptions.
var (
	NewFileBlobStore   = content.NewFileStore
	NewMemoryBlobStore = content.NewMemoryStore
	NewS3BlobStore     = content.NewS3Store
)

// Config selects Social features. A nil feature is not registered.
type Config struct {
	// Content enables remote content (legacy CreateContent + PUT/GET and RemoteAssets) from JSON
	// configuration. ContentBase supplies hooks (AuthorizeRead) and is merged with it. RemoteAssets
	// binds each upload to a per-asset pseudonym (a client-held secret), never to an account.
	Content     *ContentConfig
	ContentBase ContentOptions
	// ContentAdapters enables remote content from adapters built in code. Mutually exclusive with
	// Content.
	ContentAdapters *ContentOptions
	// Rooms enables the custodial group invite-code Join service. Never set it for Slowpost.
	Rooms *RoomsConfig
	// Login enables the non-custodial login.v2 service (docs/go/login-v2.md). Only the providers
	// configured in it are served.
	Login *LoginConfig
	// Clock signs time-limited delivery URLs; nil uses the system clock.
	Clock interface{ Now() time.Time }
}

// Extensions validates cfg and returns the selected extensions in registration order. The first is
// always the owner-only read policy (AccessPolicy), whatever features are selected.
func Extensions(ctx context.Context, cfg Config) ([]lockers.Extension, error) {
	out := []lockers.Extension{accessExtension{}}
	clock := cfg.Clock
	if clock == nil {
		clock = lockers.SystemClock{}
	}
	switch {
	case cfg.Content != nil && cfg.ContentAdapters != nil:
		return nil, errors.New("social: set Content or ContentAdapters, not both")
	case cfg.Content != nil:
		e, err := content.NewFromConfig(ctx, *cfg.Content, clock, cfg.ContentBase)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	case cfg.ContentAdapters != nil:
		e, err := content.New(*cfg.ContentAdapters)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if cfg.Rooms != nil {
		e, err := rooms.New(*cfg.Rooms)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	if cfg.Login != nil {
		e, err := login.New(*cfg.Login)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}
