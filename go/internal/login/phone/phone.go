// Package phone holds the phone-OTP pieces of login.v2 (docs/go/login-v2.md §5.4): E.164
// normalization, code generation and hashing, the redacted label, and SMS senders.
//
// Codes and full numbers are never logged by anything in this package.
package phone

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/nyaruka/phonenumbers"
)

// ErrInvalidNumber is returned for anything that does not normalize to a valid E.164 number.
var ErrInvalidNumber = errors.New("phone: invalid number")

const maxInputLen = 64

var regionPattern = regexp.MustCompile(`^[A-Za-z]{2}$`)

// Normalize parses number (as entered) and returns its E.164 form. defaultRegion (ISO 3166-1
// alpha-2) is used only when the number has no leading '+'.
func Normalize(number, defaultRegion string) (string, error) {
	n := strings.TrimSpace(number)
	if n == "" || len(n) > maxInputLen || len(defaultRegion) > 8 {
		return "", ErrInvalidNumber
	}
	region := "ZZ"
	if !strings.HasPrefix(n, "+") {
		if !regionPattern.MatchString(defaultRegion) {
			return "", ErrInvalidNumber
		}
		region = strings.ToUpper(defaultRegion)
	}
	parsed, err := phonenumbers.Parse(n, region)
	if err != nil || !phonenumbers.IsValidNumber(parsed) {
		return "", ErrInvalidNumber
	}
	return phonenumbers.Format(parsed, phonenumbers.E164), nil
}

// Label is the redacted method label: "•••• " and the last two digits.
func Label(e164 string) string {
	if len(e164) < 2 {
		return "••••"
	}
	return "•••• " + e164[len(e164)-2:]
}

// CodeDigits is the OTP length.
const CodeDigits = 6

// NewCode returns a uniformly random 6-digit code from crypto/rand.
func NewCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

// HashCode is HMAC-SHA256 keyed by the per-challenge salt over the code.
func HashCode(salt []byte, code string) []byte {
	m := hmac.New(sha256.New, salt)
	m.Write([]byte(code))
	return m.Sum(nil)
}

// CodeMatches compares in constant time.
func CodeMatches(salt, hash []byte, code string) bool {
	return subtle.ConstantTimeCompare(HashCode(salt, code), hash) == 1
}

// Message is the SMS body for code.
func Message(code string) string { return "Your Social verification code is " + code }

// Sender delivers one SMS. Implementations must not log the body.
type Sender interface {
	Send(ctx context.Context, to, body string) error
}

// Twilio sends through the Twilio Messages REST API.
type Twilio struct {
	AccountSID, AuthToken, From string
	// HTTP defaults to a client with a 10 s timeout.
	HTTP *http.Client
	// BaseURL defaults to https://api.twilio.com.
	BaseURL string
}

// NewTwilio validates the credentials.
func NewTwilio(accountSID, authToken, from string) (*Twilio, error) {
	if accountSID == "" || authToken == "" || from == "" {
		return nil, errors.New("phone: twilio account SID, auth token and from number are required")
	}
	return &Twilio{AccountSID: accountSID, AuthToken: authToken, From: from}, nil
}

func (t *Twilio) Send(ctx context.Context, to, body string) error {
	base := t.BaseURL
	if base == "" {
		base = "https://api.twilio.com"
	}
	hc := t.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	form := url.Values{"To": {to}, "From": {t.From}, "Body": {body}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		base+"/2010-04-01/Accounts/"+url.PathEscape(t.AccountSID)+"/Messages.json", strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.SetBasicAuth(t.AccountSID, t.AuthToken)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hc.Do(req)
	if err != nil {
		// The URL carries no secrets, but strip it anyway so callers log only the failure class.
		return errors.New("phone: twilio request failed")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("phone: twilio status %d", resp.StatusCode)
	}
	return nil
}

// DevSink records messages in memory instead of sending them. Development and tests only; it
// never prints or logs.
type DevSink struct {
	mu   sync.Mutex
	msgs map[string][]string
}

func NewDevSink() *DevSink { return &DevSink{msgs: map[string][]string{}} }

func (d *DevSink) Send(_ context.Context, to, body string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.msgs[to] = append(d.msgs[to], body)
	return nil
}

var codePattern = regexp.MustCompile(`\b\d{6}\b`)

// LastCode returns the most recent code sent to an E.164 number, or "".
func (d *DevSink) LastCode(to string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	m := d.msgs[to]
	if len(m) == 0 {
		return ""
	}
	return codePattern.FindString(m[len(m)-1])
}
