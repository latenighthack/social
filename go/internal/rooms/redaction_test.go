package rooms

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"io"
	"log"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	roomsv1 "github.com/latenighthack/social/go/gen/rooms/v1"
)

// Logs and refused-request responses never contain a group private key or an invite code, in raw,
// hex or base64 form, across success and failure paths.
func TestSecretsAreNeverLoggedOrReturnedInErrors(t *testing.T) {
	var buf bytes.Buffer
	prevLog, prevSlog := log.Writer(), slog.Default()
	log.SetOutput(&buf)
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { log.SetOutput(prevLog); slog.SetDefault(prevSlog) })

	e := newEnv(t)
	r := newRoom(t)
	impostor := newRoom(t)
	profPriv, prof := newProfile(t)
	_, other := newProfile(t)
	secrets := [][]byte{r.priv, impostor.priv, profPriv}

	// Raw requests whose failures a caller (or a proxy log) would see.
	var refused strings.Builder
	raw := func(method string, body []byte) {
		resp, err := http.Post(e.url+apiBase+method, "application/proto", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		refused.WriteString(resp.Status + " " + resp.Header.Get("grpc-message") + " " + string(out) + "\n")
	}

	code := e.mint(r, nil)
	restricted := e.mint(r, &roomsv1.CodePolicy{AllowedProfileId: prof})
	short := e.mint(r, &roomsv1.CodePolicy{ExpiryMillis: e.clock.Now().Add(time.Minute).UnixMilli()})
	secrets = append(secrets, code.Value, restricted.Value, short.Value)

	e.join(code, prof)
	e.join(restricted, other) // not allowed
	e.create(&roomsv1.CreateInviteCodeRequest{RoomId: r.id, GroupPrivateKey: impostor.priv})
	e.revoke(code, impostor.priv)
	e.revoke(code, r.priv)
	e.join(code, prof) // revoked
	e.clock.Advance(time.Hour)
	e.join(short, prof) // expired
	raw("Join", []byte{0xff, 0xff, 0xff})
	raw("CreateInviteCode", append([]byte{0x0a, 0x04}, r.priv[:4]...))

	logs := buf.String() + refused.String()
	for _, s := range secrets {
		for _, form := range []string{string(s), hex.EncodeToString(s), base64.StdEncoding.EncodeToString(s),
			base64.RawStdEncoding.EncodeToString(s), base64.URLEncoding.EncodeToString(s), base64.RawURLEncoding.EncodeToString(s)} {
			if strings.Contains(logs, form) {
				t.Fatalf("a secret reached a log or an error response (%q):\n%s", form, logs)
			}
		}
	}
}
