package aftool

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"testing"
)

type stubOutcomeUnknownErr struct{ msg string }

func (e stubOutcomeUnknownErr) Error() string        { return e.msg }
func (e stubOutcomeUnknownErr) OutcomeUnknown() bool { return true }

type stubToolReportedErr struct{ msg string }

func (e stubToolReportedErr) Error() string      { return e.msg }
func (e stubToolReportedErr) ToolReported() bool { return true }

type stubStatusErr struct {
	code int
	msg  string
}

func (e stubStatusErr) Error() string   { return e.msg }
func (e stubStatusErr) StatusCode() int { return e.code }

type stubTimeoutErr struct{}

func (stubTimeoutErr) Error() string   { return "i/o timeout" }
func (stubTimeoutErr) Timeout() bool   { return true }
func (stubTimeoutErr) Temporary() bool { return true }

func TestCanonicalJSON(t *testing.T) {
	a := CanonicalJSON(`{"b": 2, "a": {"z": 9007199254740993, "y": 1}}`)
	b := CanonicalJSON(`{"a":{"y":1,"z":9007199254740993},"b":2}`)
	if a != b {
		t.Fatalf("CanonicalJSON mismatch:\n got: %s\nwant: %s", a, b)
	}
	if !strings.Contains(a, "9007199254740993") {
		t.Fatalf("CanonicalJSON lost integer precision: %s", a)
	}
	if got := CanonicalJSON("   "); got != "{}" {
		t.Fatalf("empty CanonicalJSON = %q, want {}", got)
	}
	if got := CanonicalJSON(`{"a":1} trailing`); got != `{"a":1} trailing` {
		t.Fatalf("trailing CanonicalJSON = %q, want raw trimmed", got)
	}
}

func TestLedgerDuplicateWriteAndOverride(t *testing.T) {
	l := NewLedger()

	// 1st write succeeds and increments Changes.
	r1 := l.Begin("send_email", `{"to":"a@example.com","body":"hi"}`, false)
	if r1.Blocked {
		t.Fatalf("first write unexpectedly blocked: %s", r1.Note)
	}
	l.Finish(r1, StateCompleted, false)
	if l.Changes() != 1 {
		t.Fatalf("Changes = %d, want 1", l.Changes())
	}

	// Round 2: 2nd identical write (different key order) is blocked with guidance note.
	l.NextRound()
	r2 := l.Begin("send_email", `{"body":"hi","to":"a@example.com"}`, false)
	if !r2.Blocked || !strings.Contains(r2.Note, "already completed") {
		t.Fatalf("second write = %+v, want blocked completed note", r2)
	}
	// A concurrent/sibling duplicate in the SAME round must NOT consume the override
	// before the model has observed the guidance note.
	r2Sibling := l.Begin("send_email", `{"to":"a@example.com","body":"hi"}`, false)
	if !r2Sibling.Blocked || !strings.Contains(r2Sibling.Note, "already completed") {
		t.Fatalf("same-round sibling duplicate = %+v, want blocked completed note", r2Sibling)
	}

	// Round 3: after NextRound (model observed the note), identical write executes
	// via one-shot intentional override.
	l.NextRound()
	r3 := l.Begin("send_email", `{"to":"a@example.com","body":"hi"}`, false)
	if r3.Blocked {
		t.Fatalf("third write override unexpectedly blocked: %s", r3.Note)
	}
	l.Finish(r3, StateCompleted, false)
	if l.Changes() != 2 {
		t.Fatalf("Changes = %d, want 2", l.Changes())
	}

	// Round 4: identical write is blocked again (override was one-shot).
	l.NextRound()
	r4 := l.Begin("send_email", `{"to":"a@example.com","body":"hi"}`, false)
	if !r4.Blocked {
		t.Fatalf("fourth write should be blocked again after one-shot override")
	}
}

func TestLedgerDeliveryUnknownAndNotDelivered(t *testing.T) {
	l := NewLedger()

	// Pre-send failure (not_delivered) does NOT increment Changes and allows immediate retry.
	r1 := l.Begin("create_issue", `{"title":"bug"}`, false)
	l.Finish(r1, StateNotDelivered, false)
	if l.Changes() != 0 {
		t.Fatalf("Changes after not_delivered = %d, want 0", l.Changes())
	}
	r2 := l.Begin("create_issue", `{"title":"bug"}`, false)
	if r2.Blocked {
		t.Fatalf("retry after not_delivered unexpectedly blocked: %s", r2.Note)
	}

	// Post-send timeout (delivery_unknown) increments Changes and blocks silent retry.
	l.Finish(r2, StateDeliveryUnknown, false)
	if l.Changes() != 1 {
		t.Fatalf("Changes after delivery_unknown = %d, want 1", l.Changes())
	}
	r3 := l.Begin("create_issue", `{"title":"bug"}`, false)
	if !r3.Blocked || !strings.Contains(r3.Note, "delivery outcome is unknown") {
		t.Fatalf("retry after delivery_unknown = %+v, want blocked unknown-delivery note", r3)
	}

	// RecordOutcome must never downgrade delivery_unknown to blocked/not_delivered.
	l.RecordBlocked("create_issue", `{"title":"bug"}`)
	if st, ok := l.State("create_issue", `{"title":"bug"}`); !ok || st != StateDeliveryUnknown {
		t.Fatalf("State after RecordBlocked = (%q, %v), want (%q, true)", st, ok, StateDeliveryUnknown)
	}
}

func TestLedgerReadDedupInvalidatedByMutation(t *testing.T) {
	l := NewLedger()

	// 1st read runs and caches at changes=0.
	r1 := l.Begin("list_issues", `{"repo":"agentflow"}`, true)
	if r1.Blocked {
		t.Fatalf("first read unexpectedly blocked")
	}
	l.Finish(r1, StateCompleted, true)

	// 2nd identical read is skipped while changes==0.
	r2 := l.Begin("list_issues", `{"repo":"agentflow"}`, true)
	if !r2.Blocked || !strings.Contains(r2.Note, "Skipped duplicate read") {
		t.Fatalf("duplicate read = %+v, want blocked skip note", r2)
	}

	// An intervening write increments changes to 1.
	w := l.Begin("create_issue", `{"title":"new"}`, false)
	l.Finish(w, StateCompleted, false)

	// 3rd identical read runs fresh because changes moved.
	r3 := l.Begin("list_issues", `{"repo":"agentflow"}`, true)
	if r3.Blocked {
		t.Fatalf("read after mutation unexpectedly blocked: %s", r3.Note)
	}
	// Non-cacheable read (e.g. in-progress job) must not be deduplicated.
	l.Finish(r3, StateCompleted, false)
	r4 := l.Begin("list_issues", `{"repo":"agentflow"}`, true)
	if r4.Blocked {
		t.Fatalf("non-cacheable read unexpectedly blocked")
	}

	// Late read started before a mutation must not overwrite or delete a newer cache entry.
	l2 := NewLedger()
	staleRead := l2.Begin("get_doc", `{"id":"1"}`, true)
	w2 := l2.Begin("update_doc", `{"id":"1"}`, false)
	l2.Finish(w2, StateCompleted, false)
	freshRead := l2.Begin("get_doc", `{"id":"1"}`, true)
	l2.Finish(freshRead, StateCompleted, true)
	// Stale read finishes last (even as non-cacheable); fresh cache entry must remain valid.
	l2.Finish(staleRead, StateCompleted, false)
	dedupRead := l2.Begin("get_doc", `{"id":"1"}`, true)
	if !dedupRead.Blocked {
		t.Fatalf("fresh read cache entry was invalidated by stale read completion")
	}
}

func TestLedgerCompletedReadDoesNotBlockFirstWrite(t *testing.T) {
	l := NewLedger()

	r := l.Begin("sync", `{}`, true)
	if r.Blocked {
		t.Fatalf("first read unexpectedly blocked")
	}
	l.Finish(r, StateCompleted, true)

	// First write with identical name/args must not be blocked by the earlier read.
	w := l.Begin("sync", `{}`, false)
	if w.Blocked {
		t.Fatalf("first write was blocked by earlier completed read: %s", w.Note)
	}
	l.Finish(w, StateCompleted, false)
	if l.Changes() != 1 {
		t.Fatalf("Changes = %d, want 1", l.Changes())
	}

	// Subsequent identical write in a new round is now blocked.
	l.NextRound()
	w2 := l.Begin("sync", `{}`, false)
	if !w2.Blocked {
		t.Fatalf("second write should be blocked after first write completed")
	}
}

func TestLedgerConcurrentInFlightWriteBlocking(t *testing.T) {
	l := NewLedger()

	// Reserve an in-flight write; concurrent duplicate must be blocked without arming override.
	first := l.Begin("send_slack", `{"channel":"general","text":"hi"}`, false)
	if first.Blocked {
		t.Fatalf("first write blocked")
	}
	dup := l.Begin("send_slack", `{"text":"hi","channel":"general"}`, false)
	if !dup.Blocked || !strings.Contains(dup.Note, "already executing") {
		t.Fatalf("in-flight duplicate = %+v, want already-executing block", dup)
	}
	l.Finish(first, StateCompleted, false)

	// Because in-flight block did not arm noted, the next sequential repeat is still blocked.
	next := l.Begin("send_slack", `{"channel":"general","text":"hi"}`, false)
	if !next.Blocked {
		t.Fatalf("post-completion repeat should still be blocked on first retry")
	}

	// Stress concurrency under -race.
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res := l.Begin("parallel_tool", `{"n":1}`, i%2 == 0)
			if !res.Blocked {
				l.Finish(res, StateCompleted, true)
			}
		}(i)
	}
	wg.Wait()
}

func TestClassifyErrorAndHelpers(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want DeliveryState
	}{
		{"nil", nil, StateCompleted},
		{"outcome_unknown", stubOutcomeUnknownErr{"ambiguous"}, StateDeliveryUnknown},
		{"invalid_args", &InvalidArgumentsError{Reason: ReasonMalformedJSON, Message: "bad"}, StateNotDelivered},
		{"args_err", &ArgsError{Tool: "t", Msg: "bad"}, StateNotDelivered},
		{"typed_nil_args_err", (*ArgsError)(nil), StateNotDelivered},
		{"output_decode_err", &ArgsError{Tool: "t", What: "output", Msg: "bad output"}, StateDeliveredFailed},
		{"tool_reported", stubToolReportedErr{"400"}, StateDeliveredFailed},
		{"http_502", stubStatusErr{http.StatusBadGateway, "502"}, StateDeliveryUnknown},
		{"http_501", stubStatusErr{http.StatusNotImplemented, "501"}, StateDeliveredFailed},
		{"http_400", stubStatusErr{http.StatusBadRequest, "400"}, StateDeliveredFailed},
		{"dns_err", &net.DNSError{Err: "no such host"}, StateNotDelivered},
		{"addr_err", &net.AddrError{Err: "missing port"}, StateNotDelivered},
		{"dial_op", &net.OpError{Op: "dial", Err: errors.New("refused")}, StateNotDelivered},
		{"read_op", &net.OpError{Op: "read", Err: errors.New("reset")}, StateDeliveryUnknown},
		{"econnrefused", syscall.ECONNREFUSED, StateNotDelivered},
		{"tls_record", tls.RecordHeaderError{Msg: "bad"}, StateNotDelivered},
		{"x509_auth", x509.UnknownAuthorityError{}, StateNotDelivered},
		{"deadline", context.DeadlineExceeded, StateDeliveryUnknown},
		{"canceled", context.Canceled, StateDeliveryUnknown},
		{"eof", io.ErrUnexpectedEOF, StateDeliveryUnknown},
		{"timeout", stubTimeoutErr{}, StateDeliveryUnknown},
		{"generic", errors.New("validation failed"), StateDeliveredFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyError(tc.err); got != tc.want {
				t.Fatalf("ClassifyError(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}

	if got := ClassifyErrorText("dial tcp 127.0.0.1:443: connection refused"); got != StateNotDelivered {
		t.Fatalf("ClassifyErrorText dial = %q, want not_delivered", got)
	}
	if got := ClassifyErrorText("HTTP status 504 gateway timeout"); got != StateDeliveryUnknown {
		t.Fatalf("ClassifyErrorText 504 = %q, want delivery_unknown", got)
	}
	if got := ClassifyErrorText("HTTP status 507"); got != StateDeliveryUnknown {
		t.Fatalf("ClassifyErrorText 507 = %q, want delivery_unknown", got)
	}
	if got := ClassifyErrorText("HTTP status 501"); got != StateDeliveredFailed {
		t.Fatalf("ClassifyErrorText 501 = %q, want delivered_failed", got)
	}
	if got := ClassifyErrorText("HTTP status 5001"); got != StateDeliveredFailed {
		t.Fatalf("ClassifyErrorText 5001 = %q, want delivered_failed", got)
	}
	if got := ClassifyErrorText("permission denied"); got != StateDeliveredFailed {
		t.Fatalf("ClassifyErrorText 403 = %q, want delivered_failed", got)
	}

	if msg, ok := ResultErrorMessage(`{"error":"bad input"}`); !ok || msg != "bad input" {
		t.Fatalf("ResultErrorMessage string = (%q, %v)", msg, ok)
	}
	if msg, ok := ResultErrorMessage(`{"message":{"locale":"en"},"error":"write failed"}`); !ok || msg != "write failed" {
		t.Fatalf("ResultErrorMessage non-string message = (%q, %v)", msg, ok)
	}
	if msg, ok := ResultErrorMessage(`{"error":{"message":"nested fail"}}`); !ok || msg != "nested fail" {
		t.Fatalf("ResultErrorMessage object = (%q, %v)", msg, ok)
	}
	if msg, ok := ResultErrorMessage(`{"error":{"code":"E_CONFLICT"}}`); !ok || !strings.Contains(msg, "E_CONFLICT") {
		t.Fatalf("ResultErrorMessage object without message = (%q, %v)", msg, ok)
	}
	if msg, ok := ResultErrorMessage(`{"error":["rate_limited"]}`); !ok || !strings.Contains(msg, "rate_limited") {
		t.Fatalf("ResultErrorMessage array without message = (%q, %v)", msg, ok)
	}
	if _, ok := ResultErrorMessage(`{"error":{ }}`); ok {
		t.Fatalf("ResultErrorMessage empty whitespace object should be false")
	}
	if _, ok := ResultErrorMessage(`{"error":[ ]}`); ok {
		t.Fatalf("ResultErrorMessage empty whitespace array should be false")
	}
	if _, ok := ResultErrorMessage(`{"ok":true}`); ok {
		t.Fatalf("ResultErrorMessage ok should be false")
	}

	if !IsInProgressJSON(`{"status":"running","id":"job-1"}`) {
		t.Fatalf("IsInProgressJSON(running) = false, want true")
	}
	if IsInProgressJSON(`{"status":"completed"}`) {
		t.Fatalf("IsInProgressJSON(completed) = true, want false")
	}
}
