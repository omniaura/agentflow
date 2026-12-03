package afrouter

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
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
}
