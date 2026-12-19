package login

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	loginv2 "github.com/latenighthack/social/go/gen/login/v2"
	"github.com/latenighthack/social/go/internal/host"
)

// raceNumber is a valid fictional US number unique to (round, slot).
func raceNumber(round, slot int) string { return fmt.Sprintf("+1415555%02d%02d", 10+round%80, slot) }

// raceResult is what one racing request got back; err is a transport or server error (an
// internal error from a deadlock would land here).
type raceResult struct {
	result loginv2.LoginResult
	err    error
}

// tryBind and tryCreate are h.bind and h.createWithPlatform for goroutines: they report failures
// instead of calling t.Fatal off the test goroutine.
func (h *harness) tryBind(a *acct, ticket []byte) raceResult {
	auth := &loginv2.AccountAuthorization{BindTicketHash: sha(ticket),
		Operation: &loginv2.AccountAuthorization_Bind{Bind: &loginv2.BindOperation{}}}
	var r loginv2.BindResponse
	err := h.c.Call(context.Background(), svcName+"Bind", &loginv2.BindRequest{BindTicket: ticket, Authorization: h.signed(a, auth)}, &r)
	return raceResult{r.Result, err}
}

func (h *harness) tryCreate(a *acct, ticket []byte) raceResult {
	auth := &loginv2.AccountAuthorization{BindTicketHash: sha(ticket),
		Operation: &loginv2.AccountAuthorization_CreateAccount{CreateAccount: &loginv2.CreateAccountOperation{
			Keyring: a.keyring(h.t), Wrappers: []*loginv2.RootWrapper{a.platformWrapper(h.t)}}}}
	var r loginv2.CreateAccountResponse
	err := h.c.Call(context.Background(), svcName+"CreateAccount", &loginv2.CreateAccountRequest{BindTicket: ticket, Authorization: h.signed(a, auth)}, &r)
	return raceResult{r.Result, err}
}

// together runs fns at the same moment and returns their results in order.
func together(fns ...func() raceResult) []raceResult {
	out := make([]raceResult, len(fns))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, f := range fns {
		wg.Add(1)
		go func() { defer wg.Done(); <-start; out[i] = f() }()
	}
	close(start)
	wg.Wait()
	return out
}

// holder is the account a phone number is bound to ("" when unbound), read from the database.
func (h *harness) holder(number string) (string, int) {
	h.t.Helper()
	subject := h.ext.svc.subject(kPhone, []byte(number))
	rows, err := h.ext.svc.deps.DB.Raw().Query(h.ext.svc.q(`SELECT account_id FROM login_methods WHERE kind = ? AND subject = ?`), int64(kPhone), subject)
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id []byte
		if err := rows.Scan(&id); err != nil {
			h.t.Fatal(err)
		}
		ids = append(ids, string(id))
	}
	if len(ids) == 0 {
		return "", 0
	}
	return ids[0], len(ids)
}

// pgDeadlocks is the database's deadlock count (0 on other dialects).
func (h *harness) pgDeadlocks() int64 {
	h.t.Helper()
	if h.ext.svc.deps.Dialect != host.Postgres {
		return 0
	}
	var n int64
	if err := h.queryRow(`SELECT deadlocks FROM pg_stat_database WHERE datname = current_database()`).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func (h *harness) noInternalErrors() {
	h.t.Helper()
	if strings.Contains(h.logs.String(), "login: internal error") {
		h.t.Fatalf("an internal error was logged:\n%s", h.logs.String())
	}
}

// TestPhoneSwapRace has two accounts take each other's numbers at the same moment: the opposite
// lock orders that used to deadlock on PostgreSQL. Both requests must succeed and the numbers must
// end up swapped, each bound exactly once.
func TestPhoneSwapRace(t *testing.T) {
	h := newHarness(t)
	const rounds = 25
	deadlocks := h.pgDeadlocks()
	for i := range rounds {
		n1, n2 := raceNumber(i, 1), raceNumber(i, 2)
		a, b := newAcct(t), newAcct(t)
		expect(t, "A on n1", h.createWithPlatform(a, h.phone(n1).BindTicket).Result, rOK)
		expect(t, "B on n2", h.createWithPlatform(b, h.phone(n2).BindTicket).Result, rOK)
		tA := h.phone(n2).BindTicket // A takes B's number
		tB := h.phone(n1).BindTicket // B takes A's number
		res := together(
			func() raceResult { return h.tryBind(a, tA) },
			func() raceResult { return h.tryBind(b, tB) },
		)
		for who, r := range res {
			if r.err != nil || r.result != rOK {
				t.Fatalf("round %d request %d: %v %v", i, who, r.result, r.err)
			}
		}
		for number, want := range map[string]*acct{n1: b, n2: a} {
			got, n := h.holder(number)
			if n != 1 || got != string(want.id) {
				t.Fatalf("round %d: %s bound %d times, to the wrong account=%v", i, number, n, got != string(want.id))
			}
		}
	}
	h.noInternalErrors()
	// The host retries a deadlock victim, so a lock-order bug is invisible in the results (it only
	// costs the deadlock timeout per round). PostgreSQL's own counter exposes it.
	if h.ext.svc.deps.Dialect == host.Postgres {
		time.Sleep(2 * time.Second) // statistics are flushed lazily
		if n := h.pgDeadlocks() - deadlocks; n != 0 {
			t.Fatalf("PostgreSQL detected %d deadlocks", n)
		}
	}
	if n := h.count("login_methods"); n != 2*rounds {
		t.Fatalf("methods %d, want %d", n, 2*rounds)
	}
}

// TestPhoneTakeoverRace has several accounts, new and existing, redeem tickets for one number at
// once. The phone moves immediately for each verified redemption, so none is refused; the number
// ends up with whichever commits last, bound exactly once, and every ticket stays single-use.
func TestPhoneTakeoverRace(t *testing.T) {
	h := newHarness(t)
	const rounds, creators, binders = 5, 2, 2
	for i := range rounds {
		number := raceNumber(i, 9)
		old := newAcct(t)
		expect(t, "initial holder", h.createWithPlatform(old, h.phone(number).BindTicket).Result, rOK)
		var redeemers []*acct
		var tickets [][]byte
		var fns []func() raceResult
		for j := range creators + binders {
			a := newAcct(t)
			if j >= creators {
				expect(t, "existing account", h.createWithPlatform(a, h.social(kGoogle, fmt.Sprintf("race-%d-%d", i, j)).BindTicket).Result, rOK)
			}
			ticket := h.phone(number).BindTicket
			redeemers, tickets = append(redeemers, a), append(tickets, ticket)
			if j < creators {
				fns = append(fns, func() raceResult { return h.tryCreate(a, ticket) })
			} else {
				fns = append(fns, func() raceResult { return h.tryBind(a, ticket) })
			}
		}
		for who, r := range together(fns...) {
			if r.err != nil || r.result != rOK {
				t.Fatalf("round %d redeemer %d: %v %v", i, who, r.result, r.err)
			}
		}
		got, n := h.holder(number)
		if n != 1 {
			t.Fatalf("round %d: number bound %d times", i, n)
		}
		winners := 0
		for _, a := range redeemers {
			if got == string(a.id) {
				winners++
			}
		}
		if winners != 1 {
			t.Fatalf("round %d: the holder is not one of the redeemers", i)
		}
		if l := h.list(old); l.Result != rOK || len(l.Methods) != 0 {
			t.Fatalf("round %d: previous holder keeps %v", i, l.Methods)
		}
		// Every ticket was consumed once, by its own redeemer, and cannot be replayed by others.
		for j, ticket := range tickets {
			var by []byte
			if err := h.queryRow(`SELECT consumed_by_account_id FROM login_bind_tickets WHERE ticket_hash = ?`, sha(ticket)).Scan(&by); err != nil || string(by) != string(redeemers[j].id) {
				t.Fatalf("round %d ticket %d consumed by the wrong account: %v", i, j, err)
			}
			if r := h.createWithPlatform(newAcct(t), ticket).Result; r != rInvalid {
				t.Fatalf("round %d ticket %d replayed by another account: %v", i, j, r)
			}
		}
	}
	h.noInternalErrors()
}
