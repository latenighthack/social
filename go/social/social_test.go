package social_test

import (
	"context"
	"testing"

	"github.com/latenighthack/lockers/go/lockerstest"
	loginv2 "github.com/latenighthack/social/go/gen/login/v2"
	"github.com/latenighthack/social/go/social"
	"github.com/latenighthack/social/go/socialtest"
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
	if len(exts) != 3 {
		t.Fatalf("want 3 extensions, got %d", len(exts))
	}
	opts := []lockerstest.Option{}
	for _, e := range exts {
		opts = append(opts, lockerstest.WithExtension(e))
	}
	lockerstest.Start(t, opts...)
}

func TestNothingSelectedRegistersOnlyTheAccessPolicy(t *testing.T) {
	exts, err := social.Extensions(context.Background(), social.Config{})
	if err != nil || len(exts) != 1 {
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

func TestLoginComposesOnLockersHost(t *testing.T) {
	sms := social.NewDevSmsSink()
	exts, err := social.Extensions(context.Background(), social.Config{
		Login: &social.LoginConfig{
			DevelopmentMode: true,
			Phone:           &social.LoginPhoneConfig{Sender: sms},
			Passkey:         &social.LoginPasskeyConfig{RPID: "localhost", Origins: []string{"https://localhost"}},
		},
	})
	if err != nil || len(exts) != 2 {
		t.Fatalf("exts=%d err=%v", len(exts), err)
	}
	srv := lockerstest.Start(t, lockerstest.WithExtension(exts[0]), lockerstest.WithExtension(exts[1]))
	c := socialtest.NewClient(srv.URL)
	const svc = "com.latenighthack.social.login.v2.Login/"
	ctx := context.Background()

	var start loginv2.StartPhoneCodeResponse
	if err := c.Call(ctx, svc+"StartPhoneCode", &loginv2.StartPhoneCodeRequest{PhoneNumber: "+14155550150"}, &start); err != nil || start.GetResult() != loginv2.LoginResult_LOGIN_RESULT_OK {
		t.Fatalf("start: %v %v", start.GetResult(), err)
	}
	var verify loginv2.AuthenticateResponse
	req := &loginv2.VerifyPhoneCodeRequest{PhoneNumber: "+14155550150", Code: sms.LastCode("+14155550150")}
	if err := c.Call(ctx, svc+"VerifyPhoneCode", req, &verify); err != nil || verify.GetResult() != loginv2.LoginResult_LOGIN_RESULT_NEEDS_BINDING {
		t.Fatalf("verify: %v %v", verify.GetResult(), err)
	}
}

func TestLoginRefusesInsecureProductionConfig(t *testing.T) {
	if _, err := social.Extensions(context.Background(), social.Config{Login: &social.LoginConfig{}}); err == nil {
		t.Fatal("login without an audience, identifier key or provider must fail outside development")
	}
	twilio, err := social.NewTwilioSmsSender("AC00000000000000000000000000000000", "token", "+14155550100")
	if err != nil {
		t.Fatal(err)
	}
	var _ social.SmsSender = twilio
}
