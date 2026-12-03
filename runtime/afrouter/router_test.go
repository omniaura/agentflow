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
