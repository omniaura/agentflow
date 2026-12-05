package afrouter

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

type memOrder struct {
	mu    sync.RWMutex
	rules map[string][]ProviderRule
}

func (m *memOrder) OrderedProviders(_ context.Context, serviceID string) []ProviderRule {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.rules[serviceID]
}

type memEmitter struct {
	mu     sync.Mutex
	events []Event
}

func (m *memEmitter) Emit(_ context.Context, ev Event) {
	m.mu.Lock()
	m.events = append(m.events, ev)
	m.mu.Unlock()
}

func TestRouterFailoverCircuitAndDynamicOrder(t *testing.T) {
	now := time.Date(2026, 12, 3, 5, 0, 0, 0, time.UTC)
	order := &memOrder{}
	emitter := &memEmitter{}

	r := New[string]("proxy", "Hosted Proxy",
		WithOrderResolver[string](order),
		WithEventEmitter[string](emitter),
		WithFailureThreshold[string](2),
		WithCircuitCooldown[string](30*time.Second),
		WithRetryableClassifier[string](func(err error) bool { return err != nil }),
		WithClock[string](func() time.Time { return now }),
	)
	r.Register("webshare", "Webshare", "ws").Register("urnetwork", "URnetwork", "ur")

	used, err := r.Call(t.Context(), "connect", func(_ context.Context, e Entry[string]) error {
		if e.ID == "webshare" {
			return errors.New("upstream 503")
		}
		return nil
	})
	if err != nil || used != "urnetwork" {
		t.Fatalf("failover = (%q, %v), want (urnetwork, nil)", used, err)
	}

	// Second failure opens circuit for webshare.
	_, _ = r.Call(t.Context(), "connect", func(_ context.Context, e Entry[string]) error {
		if e.ID == "webshare" {
			return errors.New("upstream 503")
		}
		return nil
	})
	if got := r.EffectiveIDs(t.Context()); len(got) != 1 || got[0] != "urnetwork" {
		t.Fatalf("EffectiveIDs while tripped = %v, want [urnetwork]", got)
	}

	// Half-open recovery after cooldown.
	now = now.Add(31 * time.Second)
	used, err = r.Call(t.Context(), "connect", func(_ context.Context, _ Entry[string]) error { return nil })
	if err != nil || used != "webshare" {
		t.Fatalf("recovery = (%q, %v), want (webshare, nil)", used, err)
	}

	// Control plane disables webshare dynamically.
	order.mu.Lock()
	order.rules = map[string][]ProviderRule{
		"proxy": {
			{ID: "webshare", Enabled: false, Rank: 1},
			{ID: "urnetwork", Enabled: true, Rank: 2},
		},
	}
	order.mu.Unlock()
	if got := r.EffectiveIDs(t.Context()); len(got) != 1 || got[0] != "urnetwork" {
		t.Fatalf("EffectiveIDs when disabled = %v, want [urnetwork]", got)
	}

	if len(emitter.events) < 4 {
		t.Fatalf("expected failure/failover/circuit_opened/recovered events, got %+v", emitter.events)
	}
	sawRouteChanged := false
	for _, ev := range emitter.events {
		if ev.Type == EventRouteChanged {
			sawRouteChanged = true
		}
	}
	if !sawRouteChanged {
		t.Fatalf("expected %q event after dynamic order change, got %+v", EventRouteChanged, emitter.events)
	}
}

func TestRouterCallerCancellationDoesNotTripOrFailover(t *testing.T) {
	emitter := &memEmitter{}
	r := New[string]("proxy", "Hosted Proxy",
		WithEventEmitter[string](emitter),
		WithFailureThreshold[string](1),
	)
	r.Register("webshare", "Webshare", "ws").Register("urnetwork", "URnetwork", "ur")

	for _, tc := range []struct {
		name  string
		mkCtx func() (context.Context, context.CancelFunc)
		err   error
	}{
		{
			name: "canceled",
			mkCtx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				return ctx, cancel
			},
			err: context.Canceled,
		},
		{
			name: "deadline_exceeded",
			mkCtx: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
			},
			err: context.DeadlineExceeded,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := tc.mkCtx()
			defer cancel()
			calls := 0
			used, err := r.Call(ctx, "connect", func(_ context.Context, _ Entry[string]) error {
				calls++
				return tc.err
			})
			if !errors.Is(err, tc.err) || used != "webshare" || calls != 1 {
				t.Fatalf("Call = (%q, %v, calls=%d), want (webshare, %v, calls=1)", used, err, calls, tc.err)
			}
			for _, h := range r.HealthSnapshots(t.Context()) {
				if h.TotalFailures != 0 || h.ConsecutiveFailures != 0 {
					t.Fatalf("expected zero failures recorded on caller %s, got %+v", tc.name, h)
				}
			}
		})
	}
}

func TestRouterSingleTrippedProbeAndDisabledHealthSnapshot(t *testing.T) {
	now := time.Date(2026, 12, 3, 5, 0, 0, 0, time.UTC)
	order := &memOrder{}
	emitter := &memEmitter{}
	r := New[string]("proxy", "Hosted Proxy",
		WithOrderResolver[string](order),
		WithEventEmitter[string](emitter),
		WithFailureThreshold[string](1),
		WithCircuitCooldown[string](30*time.Second),
		WithClock[string](func() time.Time { return now }),
	)
	r.Register("webshare", "Webshare", "ws").Register("urnetwork", "URnetwork", "ur")

	// Trip webshare at t=0 (reopens at t=30s), then urnetwork at t=5s (reopens at t=35s).
	r.RecordFailure(t.Context(), "webshare", "connect", errors.New("boom"))
	now = now.Add(5 * time.Second)
	r.RecordFailure(t.Context(), "urnetwork", "connect", errors.New("boom"))

	// When all enabled providers are open, Effective returns only the single earliest-expiring tripped provider.
	got := r.EffectiveIDs(t.Context())
	if len(got) != 1 || got[0] != "webshare" {
		t.Fatalf("EffectiveIDs with all tripped = %v, want [webshare]", got)
	}

	// Disabled provider emits HealthDisabled in RecordFailure / RecordSuccess snapshots.
	order.mu.Lock()
	order.rules = map[string][]ProviderRule{
		"proxy": {
			{ID: "webshare", Enabled: false, Rank: 1},
			{ID: "urnetwork", Enabled: true, Rank: 2},
		},
	}
	order.mu.Unlock()
	r.RecordFailure(t.Context(), "webshare", "connect", errors.New("still down"))
	last := emitter.events[len(emitter.events)-1]
	if last.Health == nil || last.Health.Status != HealthDisabled {
		t.Fatalf("expected HealthDisabled on disabled provider event, got %+v", last.Health)
	}
}

func TestTruncateErrPreservesUTF8(t *testing.T) {
	// 239 ASCII bytes + a 3-byte UTF-8 rune crosses the 240-byte boundary.
	msg := strings.Repeat("a", 239) + "€tail"
	got := truncateErr(errors.New(msg))
	if !utf8.ValidString(got) {
		t.Fatalf("truncateErr produced invalid UTF-8: %q", got)
	}
	if len(got) > 240 || got != strings.Repeat("a", 239) {
		t.Fatalf("truncateErr = len %d (%q), want 239 ASCII bytes", len(got), got)
	}
}

func TestRouterConservativeDefaultProviderFaultClassifierAndLastKnownGoodRules(t *testing.T) {
	// 1. Default router does not blindly fail over without a retryable classifier.
	rDefault := New[string]("llm", "LLM")
	rDefault.Register("a", "A", "a").Register("b", "B", "b")
	attempts := 0
	used, err := rDefault.Call(t.Context(), "complete", func(_ context.Context, _ Entry[string]) error {
		attempts++
		return errors.New("ambiguous upstream 500")
	})
	if err == nil || used != "a" || attempts != 1 {
		t.Fatalf("default Call = (%q, %v, attempts=%d), want (a, err, 1)", used, err, attempts)
	}

	// 2. Caller error classified as non-provider-fault neither fails over nor trips the circuit.
	errBadInput := errors.New("400 bad request")
	rFault := New[string]("llm", "LLM",
		WithFailureThreshold[string](1),
		WithRetryableClassifier[string](func(err error) bool { return !errors.Is(err, errBadInput) }),
		WithProviderFaultClassifier[string](func(err error) bool { return !errors.Is(err, errBadInput) }),
	)
	rFault.Register("a", "A", "a").Register("b", "B", "b")
	for range 3 {
		if _, callErr := rFault.Call(t.Context(), "complete", func(_ context.Context, _ Entry[string]) error {
			return errBadInput
		}); !errors.Is(callErr, errBadInput) {
			t.Fatalf("expected errBadInput, got %v", callErr)
		}
	}
	for _, h := range rFault.HealthSnapshots(t.Context()) {
		if h.TotalFailures != 0 || h.Status != HealthHealthy {
			t.Fatalf("caller error should not trip provider health, got %+v", h)
		}
	}

	// 3. Nil resolver return after rules loaded preserves last-known-good kill switch.
	order := &memOrder{
		rules: map[string][]ProviderRule{
			"proxy": {
				{ID: "webshare", Enabled: false, Rank: 1},
				{ID: "urnetwork", Enabled: true, Rank: 2},
			},
		},
	}
	emitter := &memEmitter{}
	rSticky := New[string]("proxy", "Hosted Proxy",
		WithOrderResolver[string](order),
		WithEventEmitter[string](emitter),
	)
	rSticky.Register("webshare", "Webshare", "ws").Register("urnetwork", "URnetwork", "ur")
	if got := rSticky.EffectiveIDs(t.Context()); len(got) != 1 || got[0] != "urnetwork" {
		t.Fatalf("initial EffectiveIDs = %v, want [urnetwork]", got)
	}

	// Simulate transient DB/control-plane error returning nil: webshare must stay disabled!
	order.mu.Lock()
	order.rules = nil
	order.mu.Unlock()
	if got := rSticky.EffectiveIDs(t.Context()); len(got) != 1 || got[0] != "urnetwork" {
		t.Fatalf("EffectiveIDs after nil resolver blip = %v, want [urnetwork] (kill switch preserved)", got)
	}
	for _, ev := range emitter.events {
		if ev.Type == EventRouteChanged {
			t.Fatalf("unexpected route_changed flap during nil resolver blip: %+v", emitter.events)
		}
	}
}
