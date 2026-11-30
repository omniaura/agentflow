package afmodel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omniaura/agentflow/runtime/afagent"
)

func TestShrinkMaxTokensOnTimeout(t *testing.T) {
	if got := ShrinkMaxTokensOnTimeout(10000, 10000); got != 4000 {
		t.Fatalf("Shrink(10000) = %d, want 4000", got)
	}
	if got := ShrinkMaxTokensOnTimeout(2000, 10000); got != 1200 {
		t.Fatalf("Shrink(2000) = %d, want floor 1200", got)
	}
	// Never raises a caller cap that started below the floor.
	if got := ShrinkMaxTokensOnTimeout(800, 800); got != 800 {
		t.Fatalf("Shrink(800, 800) = %d, want 800", got)
	}
}

func TestShrinkJSONPayloadMaxTokens(t *testing.T) {
	raw := []byte(`{"model":"x","max_completion_tokens":8000,"max_tokens":8000,"reasoning":{"max_tokens":6000},"thinking":{"type":"enabled","budget_tokens":5000}}`)
	updated, newCap, origCap, changed := ShrinkJSONPayloadMaxTokens(raw, 0)
	if !changed || newCap != 3200 || origCap != 8000 {
		t.Fatalf("got (newCap=%d, origCap=%d, changed=%v), want (3200, 8000, true)", newCap, origCap, changed)
	}
	var m map[string]any
	if err := json.Unmarshal(updated, &m); err != nil {
		t.Fatal(err)
	}
	if int64(m["max_completion_tokens"].(float64)) != 3200 || int64(m["max_tokens"].(float64)) != 3200 {
		t.Fatalf("top-level caps not shrunk: %s", updated)
	}
	if int64(m["reasoning"].(map[string]any)["max_tokens"].(float64)) != 3199 {
		t.Fatalf("reasoning.max_tokens not clamped: %s", updated)
	}
	if int64(m["thinking"].(map[string]any)["budget_tokens"].(float64)) != 3199 {
		t.Fatalf("thinking.budget_tokens not clamped: %s", updated)
	}

	// Explicitly smaller legacy max_tokens must not be raised when shrinking max_completion_tokens.
	smallerLegacy := []byte(`{"model":"x","max_completion_tokens":8000,"max_tokens":100}`)
	updated2, newCap2, _, changed2 := ShrinkJSONPayloadMaxTokens(smallerLegacy, 0)
	if !changed2 || newCap2 != 3200 {
		t.Fatalf("smallerLegacy got (newCap=%d, changed=%v), want (3200, true)", newCap2, changed2)
	}
	var m2 map[string]any
	if err := json.Unmarshal(updated2, &m2); err != nil {
		t.Fatal(err)
	}
	if int64(m2["max_completion_tokens"].(float64)) != 3200 || int64(m2["max_tokens"].(float64)) != 100 {
		t.Fatalf("smaller legacy max_tokens was raised: %s", updated2)
	}
}

func TestParseRetryAfterAndCapRetryDelay(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	if d, ok := ParseRetryAfter("2.5", now); !ok || d != 2500*time.Millisecond {
		t.Fatalf("ParseRetryAfter(2.5) = (%v, %v)", d, ok)
	}
	httpDate := now.Add(7 * time.Second).Format(http.TimeFormat)
	if d, ok := ParseRetryAfter(httpDate, now); !ok || d != 7*time.Second {
		t.Fatalf("ParseRetryAfter(date) = (%v, %v)", d, ok)
	}
	if _, ok := ParseRetryAfter("NaN", now); ok {
		t.Fatalf("ParseRetryAfter(NaN) should be false")
	}

	ctx, cancel := context.WithDeadline(context.Background(), now.Add(3*time.Second))
	defer cancel()
	if _, ok := capRetryDelayAt(ctx, 5*time.Second, 30*time.Second, now); ok {
		t.Fatalf("expected CapRetryDelay to reject delay exceeding ctx deadline")
	}
	if d, ok := capRetryDelayAt(ctx, 2*time.Second, 30*time.Second, now); !ok || d != 2*time.Second {
		t.Fatalf("expected 2s delay within 3s deadline, got (%v, %v)", d, ok)
	}
}

type stubRoundTripper struct {
	fn        func(*http.Request) (*http.Response, error)
	closedCnt atomic.Int32
}

func (s *stubRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return s.fn(r) }
func (s *stubRoundTripper) CloseIdleConnections()                             { s.closedCnt.Add(1) }

func TestResilientTransportTimeoutShrinkAndPoolReset(t *testing.T) {
	var seenCaps []int64
	var attempts atomic.Int32
	var shrunkEvents atomic.Int32
	rt := &stubRoundTripper{
		fn: func(req *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(req.Body)
			var payload map[string]any
			_ = json.Unmarshal(b, &payload)
			seenCaps = append(seenCaps, int64(payload["max_tokens"].(float64)))
			if attempts.Add(1) == 1 {
				return &http.Response{
					StatusCode: http.StatusGatewayTimeout,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("timeout")),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
			}, nil
		},
	}

	transport := NewResilientTransport(rt, ResilientTransportConfig{
		MaxRetries: 2,
		Sleep:      func(context.Context, time.Duration) error { return nil },
		OnMaxTokensShrunk: func(_ context.Context, origCap, newCap int64, statusCode, attempt int) {
			shrunkEvents.Add(1)
		},
	})
	body := []byte(`{"max_tokens":5000}`)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.invalid/v1/chat", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := transport.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("RoundTrip = (%v, %v), want 200", resp, err)
	}
	_ = resp.Body.Close()
	if len(seenCaps) != 2 || seenCaps[0] != 5000 || seenCaps[1] != 2000 {
		t.Fatalf("seenCaps = %v, want [5000 2000]", seenCaps)
	}
	if shrunkEvents.Load() != 1 {
		t.Fatalf("shrunkEvents = %d, want 1", shrunkEvents.Load())
	}

	// 3 consecutive transport drops trigger idle-connection recycle.
	var resets atomic.Int32
	dropRT := &stubRoundTripper{
		fn: func(*http.Request) (*http.Response, error) {
			return nil, io.ErrUnexpectedEOF
		},
	}
	heal := NewResilientTransport(dropRT, ResilientTransportConfig{
		MaxRetries:              0,
		TransportResetThreshold: 3,
		OnTransportReset:        func() { resets.Add(1) },
	})
	for range 3 {
		r, _ := http.NewRequest(http.MethodGet, "https://example.invalid", nil)
		_, _ = heal.RoundTrip(r)
	}
	if heal.RecycleCount() != 1 || resets.Load() != 1 || dropRT.closedCnt.Load() != 1 {
		t.Fatalf("recycle=%d resets=%d closed=%d, want all 1", heal.RecycleCount(), resets.Load(), dropRT.closedCnt.Load())
	}
}

type stubProviderValidationErr struct {
	status int
	raw    string
	msg    string
}

func (e stubProviderValidationErr) Error() string   { return e.msg }
func (e stubProviderValidationErr) StatusCode() int { return e.status }
func (e stubProviderValidationErr) RawJSON() string { return e.raw }

func TestIsToolCallValidationError(t *testing.T) {
	errMatch := &afagent.ModelError{
		Status: http.StatusBadRequest,
		Err: stubProviderValidationErr{
			status: http.StatusBadRequest,
			raw:    `{"error":{"code":"tool_use_failed","message":"tool call validation failed: missing required field query"}}`,
			msg:    "400 Bad Request",
		},
	}
	reason, ok := IsToolCallValidationError(errMatch)
	if !ok || !strings.Contains(reason, "missing required field query") {
		t.Fatalf("IsToolCallValidationError = (%q, %v), want match", reason, ok)
	}
	if prompt := ToolCallValidationFeedbackPrompt(reason); !strings.Contains(prompt, "missing required field query") {
		t.Fatalf("unexpected feedback prompt: %s", prompt)
	}

	// Server-side function_declarations errors must NOT match.
	errServerSchema := &afagent.ModelError{
		Status: http.StatusBadRequest,
		Err: stubProviderValidationErr{
			status: http.StatusBadRequest,
			raw:    `{"error":{"code":"tool_use_failed","message":"tools[0].function_declarations[2]: invalid schema"}}`,
			msg:    "invalid schema",
		},
	}
	if _, ok := IsToolCallValidationError(errServerSchema); ok {
		t.Fatalf("function_declarations schema error should not classify as model tool validation error")
	}

	// Context overflow must NOT match.
	errOverflow := &afagent.ModelError{
		Status: http.StatusBadRequest,
		Err:    errors.New("maximum context length is 131072 tokens; tool call validation failed"),
	}
	if _, ok := IsToolCallValidationError(errOverflow); ok {
		t.Fatalf("context overflow should not classify as tool validation error")
	}

	// 500 must NOT match.
	err500 := &afagent.ModelError{
		Status: http.StatusInternalServerError,
		Err:    errors.New("tool call validation failed"),
	}
	if _, ok := IsToolCallValidationError(err500); ok {
		t.Fatalf("HTTP 500 should not classify as tool validation error")
	}

	// ModelError with nil Err or typed nil must fail closed without panicking.
	if _, ok := IsToolCallValidationError(&afagent.ModelError{Status: http.StatusBadRequest}); ok {
		t.Fatalf("ModelError with nil Err should return false without panicking")
	}
	var typedNil *afagent.ModelError
	if _, ok := IsToolCallValidationError(typedNil); ok {
		t.Fatalf("typed nil ModelError should return false without panicking")
	}
}

func TestIsUpstreamTimeoutModelError(t *testing.T) {
	for _, code := range []int{http.StatusRequestTimeout, http.StatusGatewayTimeout, 524} {
		err := &afagent.ModelError{Status: code, Err: errors.New("upstream timeout")}
		if !IsUpstreamTimeout(nil, err) {
			t.Fatalf("IsUpstreamTimeout(ModelError %d) = false, want true", code)
		}
	}
	for _, code := range []int{http.StatusBadRequest, http.StatusTooManyRequests, http.StatusInternalServerError} {
		err := &afagent.ModelError{Status: code, Err: errors.New("other error")}
		if IsUpstreamTimeout(nil, err) {
			t.Fatalf("IsUpstreamTimeout(ModelError %d) = true, want false", code)
		}
	}
}
