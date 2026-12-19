package social_test

import (
	"context"
	"testing"

	"github.com/latenighthack/lockers/go/lockerstest"
	"github.com/latenighthack/social/go/social"
)

func TestExtensionsComposeOnLockersHost(t *testing.T) {
	ctx := context.Background()
	exts, err := social.Extensions(ctx, social.Config{
		Content: &social.ContentConfig{
			PublicBaseURL: "http://example.invalid",
			Legacy:        content("disk"),
			Backends:      map[string]social.ContentBackend{"disk": {Type: "filesystem", Path: t.TempDir()}},
			Classes:       map[string]social.ContentClassConfig{"avatar": {Backend: "disk"}},
			DefaultClass:  "avatar",
		},
		Rooms: &social.RoomsConfig{DevelopmentMode: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(exts) != 2 {
		t.Fatalf("want 2 extensions, got %d", len(exts))
	}
	opts := []lockerstest.Option{}
	for _, e := range exts {
		opts = append(opts, lockerstest.WithExtension(e))
	}
	lockerstest.Start(t, opts...)
}

func TestNothingSelectedRegistersNothing(t *testing.T) {
	exts, err := social.Extensions(context.Background(), social.Config{})
	if err != nil || len(exts) != 0 {
		t.Fatalf("exts=%d err=%v", len(exts), err)
	}
}

func TestRoomsRequiresKeyOutsideDevelopment(t *testing.T) {
	if _, err := social.Extensions(context.Background(), social.Config{Rooms: &social.RoomsConfig{}}); err == nil {
		t.Fatal("rooms without a master key must fail")
	}
}

func content(backend string) social.ContentLegacyConfig {
	return social.ContentLegacyConfig{Backend: backend}
}
