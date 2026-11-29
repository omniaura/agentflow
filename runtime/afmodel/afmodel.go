// Package afmodel wraps afagent models with what an LLM gateway adds:
// retrying a provider that is rate limited or overloaded, falling back to
// another provider, and metering each call for billing. The wrappers are
// afagent.Models, so they compose with each other and with adapters:
//
//	model := afmodel.Meter(
//		afmodel.Fallback(
//			afmodel.Retry(claude, errs.ExponentialRetry(3, time.Second, 10*time.Second)),
//			gpt,
//		),
//		recordUsage,
//	)
//
// A call that already streamed text to Request.OnText or OnReasoning is
// never retried or sent to another model, so a client never sees an answer
// start twice.
//
// The provider SDKs retry on their own too; turn that off (for example
// option.WithMaxRetries(0)) when Retry should own the policy.
package afmodel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/omniaura/agentflow/runtime/afagent"
	"github.com/omniaura/go-kit/errs"
)

var (
	// ErrFirstChunkTimeout is returned by Watchdog when a model produces no
	// stream output within firstChunkTimeout.
	ErrFirstChunkTimeout = errors.New("first chunk timeout")
	// ErrStreamStall is returned by Watchdog when a streaming model stops
	// emitting chunks for stallTimeout.
	ErrStreamStall = errors.New("stream stalled")
)

// statusOverloaded is the status Anthropic answers with when it is
// overloaded.
const statusOverloaded = 529

// Transient reports whether err is a failed model call worth trying again:
// an *afagent.ModelError whose status is one of errs.TransientStatuses
// (408, 425, 429, 500, 502, 503, 504) or Anthropic's 529 (overloaded), or
// a network failure reaching the provider. A canceled or expired context is not transient: the caller
// gave up.
func Transient(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrFirstChunkTimeout) || errors.Is(err, ErrStreamStall) {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var me *afagent.ModelError
	if errors.As(err, &me) {
		return slices.Contains(errs.TransientStatuses, me.Status) || me.Status == statusOverloaded
	}
	var ne net.Error
	return errors.As(err, &ne) || errors.Is(err, io.ErrUnexpectedEOF)
}

// streamGuard wraps streaming callbacks on req to record whether any output
// reached them.
func streamGuard(req afagent.Request) (afagent.Request, *atomic.Bool) {
	var streamed atomic.Bool
	guard := func(on func(string)) func(string) {
		if on == nil {
			return nil
		}
		return func(s string) {
			streamed.Store(true)
			on(s)
		}
	}
	req.OnText = guard(req.OnText)
	req.OnReasoning = guard(req.OnReasoning)
	if on := req.OnReasoningDone; on != nil {
		req.OnReasoningDone = func() {
			streamed.Store(true)
			on()
		}
	}
	if on := req.OnToolCallDelta; on != nil {
		req.OnToolCallDelta = func(id, name, argsDelta string) {
			streamed.Store(true)
			on(id, name, argsDelta)
		}
	}
	if on := req.OnToolCallDone; on != nil {
		req.OnToolCallDone = func(id, name string) {
			streamed.Store(true)
			on(id, name)
		}
	}
	return req, &streamed
}

// Retry retries m's transient failures under policy: up to
// policy.Attempts() calls, waiting policy's backoff, or the provider's
// Retry-After when that is longer. A Retry-After beyond
// policy.MaxRetryAfter ends the retries, as does a call that streamed
// output or a canceled context.
func Retry(m afagent.Model, policy errs.RetryPolicy) afagent.Model {
	return afagent.ModelFunc(func(ctx context.Context, req afagent.Request) (afagent.Response, error) {
		req, streamed := streamGuard(req)
		for attempt := 1; ; attempt++ {
			resp, err := m.Complete(ctx, req)
			if err == nil || !Transient(err) || streamed.Load() || !policy.ShouldRetry(attempt) {
				return resp, err
			}
			delay := policy.Delay(attempt)
			var me *afagent.ModelError
			if errors.As(err, &me) && me.RetryAfter > 0 {
				if policy.MaxRetryAfter > 0 && me.RetryAfter > policy.MaxRetryAfter {
					return resp, err
				}
				delay = max(delay, me.RetryAfter)
			}
			if err := errs.Sleep(ctx, delay); err != nil {
				return afagent.Response{}, err
			}
		}
	})
}

// Fallback calls models in order, moving to the next when one fails
// transiently, and returns the last model's error when all do. A failure
// that isn't transient, such as a bad request, would fail everywhere, so
// it returns at once, as does a call that streamed text.
func Fallback(models ...afagent.Model) afagent.Model {
	return FallbackIf(Transient, models...)
}

// FallbackIf calls models in order, moving to the next when shouldFallback(err)
// returns true, and returns the last model's error when all do. A nil
// shouldFallback defaults to Transient. A canceled context or a call that
// already streamed output never falls back.
func FallbackIf(shouldFallback func(error) bool, models ...afagent.Model) afagent.Model {
	if shouldFallback == nil {
		shouldFallback = Transient
	}
	return afagent.ModelFunc(func(ctx context.Context, req afagent.Request) (afagent.Response, error) {
		if len(models) == 0 {
			return afagent.Response{}, errors.New("afmodel: Fallback has no models")
		}
		req, streamed := streamGuard(req)
		var resp afagent.Response
		var err error
		for _, m := range models {
			resp, err = m.Complete(ctx, req)
			if err == nil || ctx.Err() != nil || streamed.Load() || !shouldFallback(err) {
				return resp, err
			}
		}
		return resp, err
	})
}

// Watchdog cancels a streaming call to m if it produces no stream callback
// within firstChunkTimeout or goes silent for stallTimeout between callbacks.
// Non-streaming requests (all stream callbacks nil) bypass the watchdog. A
// non-positive timeout disables that phase. If both are non-positive, m is
// returned unchanged.
func Watchdog(m afagent.Model, firstChunkTimeout, stallTimeout time.Duration) afagent.Model {
	if firstChunkTimeout <= 0 && stallTimeout <= 0 {
		return m
	}
	return WatchdogFunc(m, func(context.Context) time.Duration { return firstChunkTimeout }, stallTimeout)
}

// WatchdogFunc is Watchdog with a per-call first-chunk timeout provider. When
// firstChunk returns a non-positive duration, the first-chunk timer is disabled
// for that call. If both firstChunk is nil and stallTimeout <= 0, m is returned
// unchanged.
func WatchdogFunc(m afagent.Model, firstChunk func(ctx context.Context) time.Duration, stallTimeout time.Duration) afagent.Model {
	if firstChunk == nil && stallTimeout <= 0 {
		return m
	}
	return afagent.ModelFunc(func(ctx context.Context, req afagent.Request) (afagent.Response, error) {
		if req.OnText == nil && req.OnReasoning == nil && req.OnReasoningDone == nil && req.OnToolCallDelta == nil && req.OnToolCallDone == nil {
			return m.Complete(ctx, req)
		}
		firstChunkTimeout := time.Duration(0)
		if firstChunk != nil {
			firstChunkTimeout = firstChunk(ctx)
		}
		if firstChunkTimeout <= 0 && stallTimeout <= 0 {
			return m.Complete(ctx, req)
		}
		callCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		activity := make(chan struct{}, 1)
		ping := func() {
			select {
			case activity <- struct{}{}:
			default:
			}
		}
		if on := req.OnText; on != nil {
			req.OnText = func(s string) {
				ping()
				on(s)
			}
		}
		if on := req.OnReasoning; on != nil {
			req.OnReasoning = func(s string) {
				ping()
				on(s)
			}
		}
		if on := req.OnReasoningDone; on != nil {
			req.OnReasoningDone = func() {
				ping()
				on()
			}
		}
		if on := req.OnToolCallDelta; on != nil {
			req.OnToolCallDelta = func(id, name, argsDelta string) {
				ping()
				on(id, name, argsDelta)
			}
		}
		if on := req.OnToolCallDone; on != nil {
			req.OnToolCallDone = func(id, name string) {
				ping()
				on(id, name)
			}
		}

		done := make(chan struct{})
		var stopOnce sync.Once
		var reason atomic.Int32 // 1 = first chunk, 2 = stall
		var wg sync.WaitGroup
		stopWatchdog := func() {
			stopOnce.Do(func() {
				cancel()
				close(done)
				wg.Wait()
			})
		}
		defer stopWatchdog()
		wg.Go(func() {
			var timer *time.Timer
			var timerCh <-chan time.Time
			stopTimer := func() {
				if timer != nil {
					timer.Stop()
					timer = nil
					timerCh = nil
				}
			}
			resetTimer := func(d time.Duration) {
				stopTimer()
				if d > 0 {
					timer = time.NewTimer(d)
					timerCh = timer.C
				}
			}
			defer stopTimer()

			seen := false
			resetTimer(firstChunkTimeout)
			for {
				select {
				case <-done:
					return
				case <-callCtx.Done():
					return
				case <-activity:
					seen = true
					resetTimer(stallTimeout)
				case <-timerCh:
					if ctx.Err() != nil {
						return
					}
					// Prioritize any activity queued concurrently with timer expiry.
					select {
					case <-activity:
						seen = true
						resetTimer(stallTimeout)
						continue
					default:
					}
					if !seen {
						reason.Store(1)
					} else {
						reason.Store(2)
					}
					cancel()
					return
				}
			}
		})

		resp, err := m.Complete(callCtx, req)
		stopWatchdog()
		if err == nil || ctx.Err() != nil {
			return resp, err
		}
		switch reason.Load() {
		case 1:
			return resp, fmt.Errorf("afmodel: %w: %w", ErrFirstChunkTimeout, err)
		case 2:
			return resp, fmt.Errorf("afmodel: %w: %w", ErrStreamStall, err)
		default:
			return resp, err
		}
	})
}

// Call is one model call, as Meter records it.
type Call struct {
	Request  afagent.Request
	Response afagent.Response
	Err      error
	Duration time.Duration
}

// Meter calls record after each call to m, failed or not, with its usage
// in Call.Response.Usage: for billing, quotas or metrics. Wrap each
// provider to meter them apart.
func Meter(m afagent.Model, record func(ctx context.Context, c Call)) afagent.Model {
	return afagent.ModelFunc(func(ctx context.Context, req afagent.Request) (afagent.Response, error) {
		start := time.Now()
		resp, err := m.Complete(ctx, req)
		record(ctx, Call{Request: req, Response: resp, Err: err, Duration: time.Since(start)})
		return resp, err
	})
}
