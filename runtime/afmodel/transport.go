package afmodel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/omniaura/agentflow/runtime/afagent"
)

const (
	// TimeoutMaxTokensShrinkFactor scales down high max_tokens budgets when a
	// non-streamed or pre-first-token retry fires specifically due to an
	// upstream timeout (for example runaway reasoning generation).
	TimeoutMaxTokensShrinkFactor = 0.4
	// TimeoutMaxTokensFloor is the lower bound for timeout-adaptive max_tokens
	// shrinking. Callers that originally requested fewer tokens than this floor
	// keep their original cap unchanged.
	TimeoutMaxTokensFloor int64 = 1200
	// QuickDropThreshold separates fast transient network drops (<5s) from
	// stalled/slow timeouts in retry accounting.
	QuickDropThreshold = 5 * time.Second
	// DefaultTransportResetThreshold is the number of consecutive transport
	// drops on a client before idle HTTP connections are closed and recycled.
	DefaultTransportResetThreshold = 3
	// DefaultMaxRetryAfter bounds Retry-After waits so an upstream header
	// cannot stall a request indefinitely.
	DefaultMaxRetryAfter = 30 * time.Second
	// DefaultRetryBaseDelay is the initial backoff delay when Retry-After is
	// absent.
	DefaultRetryBaseDelay = 500 * time.Millisecond
	// DefaultRetryMaxDelay caps exponential backoff when Retry-After is absent.
	DefaultRetryMaxDelay = 8 * time.Second
)

const (
	minReasoningBudgetCap = int64(1024)
)

// ShrinkMaxTokensOnTimeout reduces a high max_tokens / max_completion_tokens
// budget by TimeoutMaxTokensShrinkFactor (0.4) with floor TimeoutMaxTokensFloor
// (1200). The returned cap never exceeds originalCap (when positive) and never
// shrinks below the floor when the caller's original cap was already at or
// below the floor.
func ShrinkMaxTokensOnTimeout(current, originalCap int64) int64 {
	if current <= 0 {
		return 0
	}
	ceiling := current
	if originalCap > 0 && originalCap < ceiling {
		ceiling = originalCap
	}
	if ceiling <= TimeoutMaxTokensFloor {
		return ceiling
	}
	shrunk := int64(float64(current) * TimeoutMaxTokensShrinkFactor)
	shrunk = max(shrunk, TimeoutMaxTokensFloor)
	return min(shrunk, ceiling)
}

// ShrinkJSONPayloadMaxTokens shrinks max_completion_tokens / max_tokens in a
// JSON LLM request payload after an upstream timeout, also clamping nested
// OpenRouter reasoning.max_tokens and Anthropic thinking.budget_tokens below
// the shrunk cap. It returns the updated JSON bytes, the new token cap, the
// caller's original cap, and whether the payload changed.
func ShrinkJSONPayloadMaxTokens(body []byte, originalCap int64) ([]byte, int64, int64, bool) {
	if len(body) == 0 {
		return body, 0, originalCap, false
	}
	var payload map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&payload); err != nil || payload == nil {
		return body, 0, originalCap, false
	}

	field := ""
	var current int64
	for _, candidate := range []string{"max_completion_tokens", "max_tokens"} {
		raw, ok := payload[candidate]
		if !ok {
			continue
		}
		if n, valid := jsonPositiveInt64(raw); valid {
			field = candidate
			current = n
			break
		}
	}
	if field == "" || current <= 0 {
		return body, 0, originalCap, false
	}
	if originalCap <= 0 {
		originalCap = current
	}
	next := ShrinkMaxTokensOnTimeout(current, originalCap)
	if next <= 0 || next >= current {
		return body, current, originalCap, false
	}
	payload[field] = next
	if field == "max_completion_tokens" {
		if legacy, hasLegacy := payload["max_tokens"]; hasLegacy {
			if legacyCap, valid := jsonPositiveInt64(legacy); valid && legacyCap > next {
				payload["max_tokens"] = next
			}
		}
	}
	clampNestedReasoningBudget(payload, next)

	updated, err := json.Marshal(payload)
	if err != nil {
		return body, current, originalCap, false
	}
	return updated, next, originalCap, true
}

func jsonPositiveInt64(v any) (int64, bool) {
	switch typed := v.(type) {
	case json.Number:
		if i, err := typed.Int64(); err == nil && i > 0 {
			return i, true
		}
		if f, err := typed.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 1 {
			return int64(f), true
		}
	case float64:
		if !math.IsNaN(typed) && !math.IsInf(typed, 0) && typed >= 1 {
			return int64(typed), true
		}
	case int64:
		if typed > 0 {
			return typed, true
		}
	case int:
		if typed > 0 {
			return int64(typed), true
		}
	}
	return 0, false
}

func clampNestedReasoningBudget(payload map[string]any, outputCap int64) {
	if reasoning, ok := payload["reasoning"].(map[string]any); ok {
		if raw, exists := reasoning["max_tokens"]; exists {
			if budget, valid := jsonPositiveInt64(raw); valid && budget >= outputCap {
				if outputCap > minReasoningBudgetCap {
					reasoning["max_tokens"] = outputCap - 1
				} else {
					delete(reasoning, "max_tokens")
				}
			}
		}
	}
	if thinking, ok := payload["thinking"].(map[string]any); ok {
		if raw, exists := thinking["budget_tokens"]; exists {
			if budget, valid := jsonPositiveInt64(raw); valid && budget >= outputCap {
				if outputCap > minReasoningBudgetCap {
					thinking["budget_tokens"] = outputCap - 1
				} else {
					thinking["type"] = "disabled"
					delete(thinking, "budget_tokens")
				}
			}
		}
	}
}

// ParseRetryAfter parses an HTTP Retry-After header (delta-seconds or
// HTTP-date) relative to now. Negative or past values clamp to zero.
func ParseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return 0, false
	}
	if secs, err := strconv.ParseFloat(trimmed, 64); err == nil {
		if math.IsNaN(secs) || math.IsInf(secs, 0) {
			return 0, false
		}
		if secs <= 0 {
			return 0, true
		}
		maxSeconds := float64(math.MaxInt64) / float64(time.Second)
		if secs >= maxSeconds {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(secs * float64(time.Second)), true
	}
	for _, layout := range []string{http.TimeFormat, time.RFC1123Z, time.RFC850, time.ANSIC} {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			delay := parsed.Sub(now)
			if delay < 0 {
				return 0, true
			}
			return delay, true
		}
	}
	return 0, false
}

// CapRetryDelay bounds delay by maxDelay and verifies it fits within ctx's
// remaining deadline. It returns ok=false when ctx is already done or waiting
// would meet or exceed ctx's deadline so callers fail fast instead of sleeping
// past their own timeout.
func CapRetryDelay(ctx context.Context, delay, maxDelay time.Duration) (time.Duration, bool) {
	return capRetryDelayAt(ctx, delay, maxDelay, time.Now())
}

func capRetryDelayAt(ctx context.Context, delay, maxDelay time.Duration, now time.Time) (time.Duration, bool) {
	if ctx != nil && ctx.Err() != nil {
		return 0, false
	}
	if delay < 0 {
		delay = 0
	}
	if maxDelay > 0 && delay > maxDelay {
		delay = maxDelay
	}
	if ctx != nil {
		if deadline, hasDeadline := ctx.Deadline(); hasDeadline {
			remaining := deadline.Sub(now)
			if remaining <= 0 || delay >= remaining {
				return 0, false
			}
		}
	}
	return delay, true
}

// IsUpstreamTimeout reports whether an HTTP attempt or model call failed due
// to an upstream timeout (HTTP 408/504/524 on resp or wrapped *afagent.ModelError
// / StatusCode() error, ErrFirstChunkTimeout, ErrStreamStall, net.Error timeout,
// or context.DeadlineExceeded).
func IsUpstreamTimeout(resp *http.Response, err error) bool {
	if resp != nil && isTimeoutStatus(resp.StatusCode) {
		return true
	}
	if err == nil {
		return false
	}
	if errors.Is(err, ErrFirstChunkTimeout) || errors.Is(err, ErrStreamStall) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var me *afagent.ModelError
	if errors.As(err, &me) && me != nil && isTimeoutStatus(me.Status) {
		return true
	}
	var statusErr interface{ StatusCode() int }
	if errors.As(err, &statusErr) && isTimeoutStatus(statusErr.StatusCode()) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func isTimeoutStatus(code int) bool {
	switch code {
	case http.StatusRequestTimeout, http.StatusGatewayTimeout, 524:
		return true
	default:
		return false
	}
}

// IsRetryableStatus reports whether an upstream HTTP status code is eligible
// for transport-level retry before any streamed response body is read.
func IsRetryableStatus(statusCode int) bool {
	switch statusCode {
	case http.StatusRequestTimeout,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
		524,
		statusOverloaded:
		return true
	default:
		return false
	}
}

// ResilientTransportConfig configures ResilientTransport. AttemptTimeout bounds
// only the time waiting for response headers from send; once headers arrive,
// its timer is disarmed so streaming response bodies are never truncated
// mid-stream.
type ResilientTransportConfig struct {
	Now                           func() time.Time
	Sleep                         func(context.Context, time.Duration) error
	OnTransportReset              func()
	OnMaxTokensShrunk             func(ctx context.Context, originalCap, newCap int64, statusCode, attempt int)
	CloseIdle                     func()
	AttemptTimeout                time.Duration
	BaseDelay                     time.Duration
	MaxDelay                      time.Duration
	MaxRetryAfter                 time.Duration
	QuickDropThreshold            time.Duration
	MaxRetries                    int
	MaxQuickRetries               int
	TransportResetThreshold       int
	DisableTimeoutMaxTokensShrink bool
}

// ResilientTransport wraps an http.RoundTripper with:
//   - automatic idle-connection recycling (CloseIdleConnections) after N
//     consecutive transport-level drops (default 3);
//   - optional context-aware retries with Retry-After support on 429/503
//     (capped to MaxRetryAfter and the request context deadline);
//   - separate accounting for quick transient drops (<5s) vs stalled timeouts;
//   - timeout-adaptive max_tokens shrinking (× 0.4, floor 1200) on upstream
//     timeout retries.
type ResilientTransport struct {
	base             http.RoundTripper
	cfg              ResilientTransportConfig
	recycleCount     atomic.Int64
	consecutiveDrops atomic.Int64
}

// NewResilientTransport wraps base with the given resilience configuration.
// Passing nil base defaults to http.DefaultTransport.
func NewResilientTransport(base http.RoundTripper, cfg ResilientTransportConfig) *ResilientTransport {
	if base == nil {
		base = http.DefaultTransport
	}
	return &ResilientTransport{
		base: base,
		cfg:  normalizeResilientConfig(cfg),
	}
}

// NewConnectionHealingTransport wraps base with zero hidden retries while
// tracking consecutive transport drops and calling CloseIdleConnections after
// DefaultTransportResetThreshold (3) consecutive failures.
func NewConnectionHealingTransport(base http.RoundTripper) *ResilientTransport {
	return NewResilientTransport(base, ResilientTransportConfig{
		MaxRetries:              0,
		MaxQuickRetries:         0,
		TransportResetThreshold: DefaultTransportResetThreshold,
	})
}

// NewResilientHTTPClient clones base (or a copy of http.DefaultClient when nil)
// and wraps its Transport with NewResilientTransport.
func NewResilientHTTPClient(base *http.Client, cfg ResilientTransportConfig) *http.Client {
	if base == nil {
		base = http.DefaultClient
	}
	cloned := *base
	cloned.Transport = NewResilientTransport(base.Transport, cfg)
	return &cloned
}

func normalizeResilientConfig(cfg ResilientTransportConfig) ResilientTransportConfig {
	if cfg.TransportResetThreshold <= 0 {
		cfg.TransportResetThreshold = DefaultTransportResetThreshold
	}
	if cfg.QuickDropThreshold <= 0 {
		cfg.QuickDropThreshold = QuickDropThreshold
	}
	if cfg.BaseDelay <= 0 {
		cfg.BaseDelay = DefaultRetryBaseDelay
	}
	if cfg.MaxDelay <= 0 {
		cfg.MaxDelay = DefaultRetryMaxDelay
	}
	if cfg.MaxRetryAfter <= 0 {
		cfg.MaxRetryAfter = DefaultMaxRetryAfter
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Sleep == nil {
		cfg.Sleep = sleepWithContext
	}
	return cfg
}

// Unwrap returns the underlying http.RoundTripper.
func (t *ResilientTransport) Unwrap() http.RoundTripper {
	if t == nil {
		return nil
	}
	return t.base
}

// ConsecutiveDrops returns the current consecutive transport-drop count.
func (t *ResilientTransport) ConsecutiveDrops() int64 {
	if t == nil {
		return 0
	}
	return t.consecutiveDrops.Load()
}

// RecycleCount returns how many times idle connections were recycled after
// hitting TransportResetThreshold consecutive transport drops.
func (t *ResilientTransport) RecycleCount() int64 {
	if t == nil {
		return 0
	}
	return t.recycleCount.Load()
}

// CloseIdleConnections forwards idle connection cleanup to the wrapped
// transport (if it supports CloseIdleConnections) and any configured hook.
func (t *ResilientTransport) CloseIdleConnections() {
	if t == nil {
		return
	}
	closeIdleTransport(t.base)
	if t.cfg.CloseIdle != nil {
		t.cfg.CloseIdle()
	}
}

// RoundTrip implements http.RoundTripper.
func (t *ResilientTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.Execute(req, t.base.RoundTrip)
}

// Execute runs req through send using this transport's retry, timeout-shrink,
// and connection-recycling policy. SDK middleware wrappers can call Execute
// directly with their next callback.
func (t *ResilientTransport) Execute(req *http.Request, send func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	parentCtx := req.Context()
	retriesEnabled := t.cfg.MaxRetries > 0 || t.cfg.MaxQuickRetries > 0

	var bodyBytes []byte
	replayable := req.Body == nil
	if retriesEnabled && req.Body != nil && req.GetBody != nil {
		rc, err := req.GetBody()
		if err == nil {
			readBytes, readErr := io.ReadAll(rc)
			_ = rc.Close()
			if readErr == nil {
				bodyBytes = readBytes
				replayable = true
			}
		}
	}

	origBodyOwned := req.Body != nil
	closeOrigBody := func() {
		if origBodyOwned && req.Body != nil {
			origBodyOwned = false
			_ = req.Body.Close()
		}
	}

	var originalMaxTokens int64
	fullRetries := 0
	quickRetries := 0

	for attempt := 0; ; attempt++ {
		if parentCtx.Err() != nil {
			closeOrigBody()
			return nil, parentCtx.Err()
		}

		attemptCtx := parentCtx
		var attemptCancel context.CancelFunc
		var attemptTimer *time.Timer
		var headersReceived atomic.Bool
		if t.cfg.AttemptTimeout > 0 {
			var cancelCause context.CancelCauseFunc
			attemptCtx, cancelCause = context.WithCancelCause(parentCtx)
			attemptCancel = func() { cancelCause(nil) }
			attemptTimer = time.AfterFunc(t.cfg.AttemptTimeout, func() {
				if headersReceived.CompareAndSwap(false, true) {
					cancelCause(context.DeadlineExceeded)
				}
			})
		}

		attemptReq := req.Clone(attemptCtx)
		if replayable && bodyBytes != nil {
			snap := bodyBytes
			attemptReq.Body = io.NopCloser(bytes.NewReader(snap))
			attemptReq.ContentLength = int64(len(snap))
			attemptReq.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(snap)), nil
			}
			closeOrigBody()
		} else {
			// Ownership of req.Body transfers to send per http.RoundTripper contract.
			origBodyOwned = false
		}

		started := t.cfg.Now()
		resp, err := send(attemptReq)
		elapsed := max(t.cfg.Now().Sub(started), 0)
		attemptTimedOut := false
		if attemptTimer != nil {
			if headersReceived.CompareAndSwap(false, true) {
				attemptTimer.Stop()
			} else {
				attemptTimer.Stop()
				attemptTimedOut = true
			}
		}
		if err == nil && attemptTimedOut {
			if attemptCancel != nil {
				attemptCancel()
				attemptCancel = nil
			}
			if resp != nil {
				if resp.Body != nil {
					_ = resp.Body.Close()
				}
				resp = nil
			}
			err = context.DeadlineExceeded
		} else if err != nil && attemptTimedOut && parentCtx.Err() == nil && !IsUpstreamTimeout(nil, err) {
			err = fmt.Errorf("%w: %w", context.DeadlineExceeded, err)
		}

		if err != nil {
			if attemptCancel != nil {
				attemptCancel()
			}
			if parentCtx.Err() != nil {
				return nil, parentCtx.Err()
			}
			t.recordTransportDrop()
			if !retriesEnabled || !replayable {
				return nil, err
			}
			isTimeout := IsUpstreamTimeout(nil, err)
			isQuickDrop := !isTimeout && elapsed < t.cfg.QuickDropThreshold
			delay, canRetry := t.consumeRetryBudget(parentCtx, nil, isQuickDrop, &fullRetries, &quickRetries)
			if !canRetry {
				return nil, err
			}
			if isTimeout && !t.cfg.DisableTimeoutMaxTokensShrink && len(bodyBytes) > 0 {
				if shrunk, newCap, origCap, changed := ShrinkJSONPayloadMaxTokens(bodyBytes, originalMaxTokens); changed {
					bodyBytes = shrunk
					originalMaxTokens = origCap
					if t.cfg.OnMaxTokensShrunk != nil {
						t.cfg.OnMaxTokensShrunk(parentCtx, origCap, newCap, 0, attempt+1)
					}
				}
			}
			if sleepErr := t.cfg.Sleep(parentCtx, delay); sleepErr != nil {
				return nil, sleepErr
			}
			continue
		}

		t.consecutiveDrops.Store(0)

		if !retriesEnabled || !replayable || resp == nil || !IsRetryableStatus(resp.StatusCode) {
			if attemptCancel != nil {
				if resp != nil && resp.Body != nil {
					resp.Body = &cancelOnCloseReadCloser{ReadCloser: resp.Body, cancel: attemptCancel}
				} else {
					attemptCancel()
				}
			}
			return resp, nil
		}

		if resp.Header.Get("x-should-retry") == "false" {
			if attemptCancel != nil {
				if resp.Body != nil {
					resp.Body = &cancelOnCloseReadCloser{ReadCloser: resp.Body, cancel: attemptCancel}
				} else {
					attemptCancel()
				}
			}
			return resp, nil
		}

		isTimeout := IsUpstreamTimeout(resp, nil)
		delay, canRetry := t.consumeRetryBudget(parentCtx, resp, false, &fullRetries, &quickRetries)
		if !canRetry {
			if attemptCancel != nil {
				if resp.Body != nil {
					resp.Body = &cancelOnCloseReadCloser{ReadCloser: resp.Body, cancel: attemptCancel}
				} else {
					attemptCancel()
				}
			}
			return resp, nil
		}

		statusCode := resp.StatusCode
		if attemptCancel != nil {
			attemptCancel()
		}
		if resp.Body != nil {
			_ = resp.Body.Close()
		}

		if isTimeout && !t.cfg.DisableTimeoutMaxTokensShrink && len(bodyBytes) > 0 {
			if shrunk, newCap, origCap, changed := ShrinkJSONPayloadMaxTokens(bodyBytes, originalMaxTokens); changed {
				bodyBytes = shrunk
				originalMaxTokens = origCap
				if t.cfg.OnMaxTokensShrunk != nil {
					t.cfg.OnMaxTokensShrunk(parentCtx, origCap, newCap, statusCode, attempt+1)
				}
			}
		}

		if sleepErr := t.cfg.Sleep(parentCtx, delay); sleepErr != nil {
			return nil, sleepErr
		}
	}
}

func (t *ResilientTransport) consumeRetryBudget(
	ctx context.Context,
	resp *http.Response,
	isQuickDrop bool,
	fullRetries *int,
	quickRetries *int,
) (time.Duration, bool) {
	usedQuick := false
	if isQuickDrop {
		if *quickRetries >= t.cfg.MaxQuickRetries {
			return 0, false
		}
		*quickRetries++
		usedQuick = true
	} else if *fullRetries < t.cfg.MaxRetries {
		*fullRetries++
	} else {
		return 0, false
	}

	now := t.cfg.Now()
	if resp != nil {
		if raw := resp.Header.Get("Retry-After"); raw != "" {
			if raDelay, ok := ParseRetryAfter(raw, now); ok {
				return capRetryDelayAt(ctx, raDelay, t.cfg.MaxRetryAfter, now)
			}
		}
	}

	var rawDelay time.Duration
	if usedQuick {
		rawDelay = max(min(t.cfg.BaseDelay/2, 250*time.Millisecond), 0)
	} else {
		shift := max(0, *fullRetries-1)
		rawDelay = t.cfg.BaseDelay
		for range shift {
			if rawDelay >= t.cfg.MaxDelay {
				rawDelay = t.cfg.MaxDelay
				break
			}
			rawDelay *= 2
		}
		rawDelay = min(rawDelay, t.cfg.MaxDelay)
	}
	return capRetryDelayAt(ctx, rawDelay, t.cfg.MaxDelay, now)
}

func (t *ResilientTransport) recordTransportDrop() bool {
	threshold := int64(t.cfg.TransportResetThreshold)
	if threshold <= 0 {
		threshold = DefaultTransportResetThreshold
	}
	for {
		cur := t.consecutiveDrops.Load()
		next := cur + 1
		if next >= threshold {
			if t.consecutiveDrops.CompareAndSwap(cur, 0) {
				t.recycleCount.Add(1)
				t.CloseIdleConnections()
				if t.cfg.OnTransportReset != nil {
					t.cfg.OnTransportReset()
				}
				return true
			}
			continue
		}
		if t.consecutiveDrops.CompareAndSwap(cur, next) {
			return false
		}
	}
}

func closeIdleTransport(rt http.RoundTripper) {
	type idleCloser interface {
		CloseIdleConnections()
	}
	type unwrapper interface {
		Unwrap() http.RoundTripper
	}
	for current := rt; current != nil; {
		if closer, ok := current.(idleCloser); ok {
			closer.CloseIdleConnections()
			return
		}
		if wrapped, ok := current.(unwrapper); ok {
			next := wrapped.Unwrap()
			if next == current {
				return
			}
			current = next
			continue
		}
		return
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type cancelOnCloseReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnCloseReadCloser) Close() error {
	err := c.ReadCloser.Close()
	if c.cancel != nil {
		c.cancel()
	}
	return err
}
