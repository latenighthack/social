package main

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	loginv2 "github.com/latenighthack/social/go/gen/login/v2"
	"github.com/latenighthack/social/go/socialtest"
)

func TestSIGTERMShutsDownCleanlyAfterREADY(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "socialtestd")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	cmd := exec.Command(bin, "-addr", "127.0.0.1:0")
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "READY ") {
		t.Fatalf("first line %q err %v", line, err)
	}
	addr := strings.TrimSpace(strings.TrimPrefix(line, "READY "))
	resp, err := http.Get("http://" + addr + "/api/nope.v1.Nothing/Nothing")
	if err != nil {
		t.Fatalf("listener not accepting after READY: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("exit after SIGTERM: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("did not exit after SIGTERM")
	}
}

func TestRunStopsOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- run(ctx, []string{"-addr", "127.0.0.1:0"}, pw) }()
	if line, err := bufio.NewReader(pr).ReadString('\n'); err != nil || !strings.HasPrefix(line, "READY 127.0.0.1:") {
		t.Fatalf("line %q err %v", line, err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// TestLoginWithFakes drives the dev-mode login extension the way a KMP large test does: a phone
// code through the SMS sink, then a fake Google token for a social login.
func TestLoginWithFakes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	env := map[string]string{"SOCIALTESTD_FAKE_OIDC": "1"}
	go func() {
		done <- runWith(ctx, []string{"-addr", "127.0.0.1:0", "-login", "-sms-sink"}, pw, func(k string) string { return env[k] })
	}()
	line, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "READY ") {
		t.Fatalf("line %q err %v", line, err)
	}
	base := "http://" + strings.TrimSpace(strings.TrimPrefix(line, "READY "))
	c := socialtest.NewClient(base)
	const svc = "/com.latenighthack.social.login.v2.Login/"

	var start loginv2.StartPhoneCodeResponse
	if err := c.Call(ctx, svc+"StartPhoneCode", &loginv2.StartPhoneCodeRequest{PhoneNumber: "+14155550150"}, &start); err != nil || start.Result != loginv2.LoginResult_LOGIN_RESULT_OK {
		t.Fatalf("start: %v %v", start.Result, err)
	}
	code := get(t, base+"/socialtest/sms/last?to=%2B14155550150")
	if len(code) != 6 {
		t.Fatalf("code %q", code)
	}
	var verify loginv2.AuthenticateResponse
	if err := c.Call(ctx, svc+"VerifyPhoneCode", &loginv2.VerifyPhoneCodeRequest{PhoneNumber: "+14155550150", Code: code}, &verify); err != nil || verify.Result != loginv2.LoginResult_LOGIN_RESULT_NEEDS_BINDING {
		t.Fatalf("verify: %v %v", verify.Result, err)
	}

	var nonce loginv2.RequestNonceResponse
	if err := c.Call(ctx, svc+"RequestNonce", &loginv2.RequestNonceRequest{Purpose: loginv2.NoncePurpose_NONCE_PURPOSE_OIDC}, &nonce); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Post(base+"/socialtest/oidc/google/token", "application/json", strings.NewReader(`{"sub":"g-1","nonce":"`+nonce.Nonce+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	token, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var auth loginv2.AuthenticateResponse
	if err := c.Call(ctx, svc+"AuthenticateSocial", &loginv2.AuthenticateSocialRequest{Kind: loginv2.MethodKind_METHOD_KIND_GOOGLE, IdToken: string(token), Nonce: nonce.Nonce}, &auth); err != nil || auth.Result != loginv2.LoginResult_LOGIN_RESULT_NEEDS_BINDING {
		t.Fatalf("authenticate: %v %v", auth.Result, err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, url string) string {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}
