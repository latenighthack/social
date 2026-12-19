package socialtest

import (
	"context"
	"regexp"
	"sync"
)

var codePattern = regexp.MustCompile(`\b\d{4,8}\b`)

// SMSMessage is one recorded message.
type SMSMessage struct{ To, Body string }

// SMSSink is a fake SMS gateway that records what would have been sent, per number.
// Send matches the shape of a typical `Send(ctx, to, body) error` sender interface.
type SMSSink struct {
	mu   sync.Mutex
	msgs []SMSMessage
	// Err, if set, is returned from Send after recording (simulates a failing gateway).
	Err error
}

func NewSMSSink() *SMSSink { return &SMSSink{} }

func (s *SMSSink) Send(_ context.Context, to, body string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.msgs = append(s.msgs, SMSMessage{To: to, Body: body})
	return s.Err
}

// Messages returns the messages sent to number, oldest first.
func (s *SMSSink) Messages(number string) []SMSMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []SMSMessage
	for _, m := range s.msgs {
		if m.To == number {
			out = append(out, m)
		}
	}
	return out
}

// Codes returns the verification code (first 4–8 digit run) from each message to number.
func (s *SMSSink) Codes(number string) []string {
	var out []string
	for _, m := range s.Messages(number) {
		if c := codePattern.FindString(m.Body); c != "" {
			out = append(out, c)
		}
	}
	return out
}

// LastCode is the most recent code sent to number, or "" if none.
func (s *SMSSink) LastCode(number string) string {
	if c := s.Codes(number); len(c) > 0 {
		return c[len(c)-1]
	}
	return ""
}

// Count is the total number of messages recorded across all numbers.
func (s *SMSSink) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.msgs)
}

func (s *SMSSink) Reset() {
	s.mu.Lock()
	s.msgs = nil
	s.mu.Unlock()
}
