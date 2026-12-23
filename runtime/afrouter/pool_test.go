package afrouter

import (
	"fmt"
	"math"
	"net/http"
	"testing"
	"time"
)

func TestPoolPolicyValidate(t *testing.T) {
	tests := []struct {
		name    string
		policy  PoolPolicy
		wantErr bool
	}{
		{
			name:    "empty",
			policy:  PoolPolicy{},
			wantErr: true,
		},
		{
			name: "fallback only has no primary",
			policy: PoolPolicy{Legs: []PoolLeg{
				{ID: "openrouter", Weight: 1, FallbackOnly: true},
			}},
			wantErr: true,
		},
		{
			name: "all zero weights has no active primary",
			policy: PoolPolicy{Legs: []PoolLeg{
				{ID: "impala", Weight: 0},
				{ID: "openrouter", Weight: 1, FallbackOnly: true},
			}},
			wantErr: true,
		},
		{
			name: "duplicate leg id",
			policy: PoolPolicy{Legs: []PoolLeg{
				{ID: "anthropic", Weight: 50},
				{ID: "anthropic", Weight: 50},
			}},
			wantErr: true,
		},
		{
			name: "invalid key strategy",
			policy: PoolPolicy{Legs: []PoolLeg{
				{ID: "anthropic", Weight: 100, KeyStrategy: "round-robin"},
			}},
			wantErr: true,
		},
		{
			name: "invalid concurrency ceiling",
			policy: PoolPolicy{Legs: []PoolLeg{
				{ID: "anthropic", Weight: 100, Concurrency: &LaneLimit{Initial: 16, Ceiling: 8}},
			}},
			wantErr: true,
		},
		{
			name: "valid two-layer pool",
			policy: PoolPolicy{Legs: []PoolLeg{
				{ID: "danilabs-batch", Weight: 75, Concurrency: &LaneLimit{Initial: 16, Ceiling: 32}},
				{ID: "impala", Weight: 12, Concurrency: &LaneLimit{Initial: 16, Ceiling: 128}},
				{ID: "gm", Weight: 12},
				{ID: "openrouter", Weight: 1, Overflow: true, Concurrency: &LaneLimit{Initial: 256, Ceiling: 1024}},
			}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.policy.Validate()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Validate() err = %v, wantErr = %v", err, tc.wantErr)
			}
		})
	}
}

func TestOrderPoolWeightsAndStickyDrain(t *testing.T) {
	policy := PoolPolicy{Legs: []PoolLeg{
		{ID: "danilabs", Weight: 75},
		{ID: "impala", Weight: 12},
		{ID: "gm", Weight: 12},
		{ID: "openrouter", Weight: 1, FallbackOnly: true},
	}}
	keys := []PoolKey[string]{
		{LegID: "danilabs", KeyID: "dl-1", Priority: 10, Item: "dl-1"},
		{LegID: "impala", KeyID: "imp-2", Priority: 20, Item: "imp-2"},
		{LegID: "impala", KeyID: "imp-1", Priority: 10, Item: "imp-1"},
		{LegID: "gm", KeyID: "gm-1", Priority: 10, Item: "gm-1"},
		{LegID: "openrouter", KeyID: "or-2", Priority: 20, Item: "or-2"},
		{LegID: "openrouter", KeyID: "or-1", Priority: 10, Item: "or-1"},
	}

	// Deterministic per session and priority-drain order within each leg.
	first := OrderPool(policy, "session-42", keys)
	second := OrderPool(policy, "session-42", keys)
	if len(first) != len(keys) || len(second) != len(keys) {
		t.Fatalf("got %d candidates, want %d", len(first), len(keys))
	}
	for i := range first {
		if first[i].Key.KeyID != second[i].Key.KeyID {
			t.Fatalf("non-deterministic order at %d: %s vs %s", i, first[i].Key.KeyID, second[i].Key.KeyID)
		}
	}
	// Fallback-only leg always appears last, with its keys in priority order.
	if first[len(first)-2].Key.KeyID != "or-1" || first[len(first)-1].Key.KeyID != "or-2" {
		t.Fatalf("fallback keys not last in priority order: %+v", first[len(first)-2:])
	}
	// Within impala leg, imp-1 (priority 10) must always precede imp-2 (priority 20).
	imp1Idx, imp2Idx := -1, -1
	for i, c := range first {
		if c.Key.KeyID == "imp-1" {
			imp1Idx = i
		}
		if c.Key.KeyID == "imp-2" {
			imp2Idx = i
		}
	}
	if imp1Idx < 0 || imp2Idx != imp1Idx+1 {
		t.Fatalf("impala keys not contiguous priority-drain: imp-1=%d imp-2=%d", imp1Idx, imp2Idx)
	}

	// Across many sessions, primary distribution converges to configured weights (75 / 12 / 12).
	counts := map[string]int{}
	const n = 2000
	for i := range n {
		ordered := OrderPool(policy, fmt.Sprintf("sess-%d", i), keys)
		counts[ordered[0].Leg.ID]++
	}
	for leg, wantPct := range map[string]float64{"danilabs": 75.0 / 99.0, "impala": 12.0 / 99.0, "gm": 12.0 / 99.0} {
		gotPct := float64(counts[leg]) / float64(n)
		if math.Abs(gotPct-wantPct) > 0.04 {
			t.Fatalf("leg %s share = %.3f, want ~%.3f (counts=%v)", leg, gotPct, wantPct, counts)
		}
	}
	if counts["openrouter"] != 0 {
		t.Fatalf("fallback-only leg selected as primary %d times", counts["openrouter"])
	}
}

func TestOrderPoolWeightedKeysOptIn(t *testing.T) {
	policy := PoolPolicy{Legs: []PoolLeg{
		{ID: "anthropic", Weight: 100, KeyStrategy: KeyStrategyWeighted},
	}}
	keys := []PoolKey[string]{
		{LegID: "anthropic", KeyID: "k1", Priority: 10, Weight: 3, Item: "k1"},
		{LegID: "anthropic", KeyID: "k2", Priority: 20, Weight: 1, Item: "k2"},
	}
	counts := map[string]int{}
	for i := range 1000 {
		ordered := OrderPool(policy, fmt.Sprintf("s-%d", i), keys)
		counts[ordered[0].Key.KeyID]++
	}
	if counts["k1"] < 650 || counts["k2"] < 150 {
		t.Fatalf("expected ~75/25 weighted key split, got %v", counts)
	}
}

func TestRankPoolByAdaptiveDrainAndFallback(t *testing.T) {
	var ctrl Adaptive[string]
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	policy := PoolPolicy{Legs: []PoolLeg{
		{ID: "anthropic", Weight: 100},
		{ID: "openrouter", Weight: 1, FallbackOnly: true},
	}}
	keys := []PoolKey[string]{
		{LegID: "anthropic", KeyID: "claude-1", Priority: 10, Item: "claude-1"},
		{LegID: "anthropic", KeyID: "claude-2", Priority: 20, Item: "claude-2"},
		{LegID: "openrouter", KeyID: "or-1", Priority: 10, Item: "or-1"},
	}
	base := OrderPool(policy, "s1", keys)
	keyOf := func(c PoolCandidate[string]) (string, bool) { return c.Key.KeyID, true }

	// Initially claude-1 is primary.
	ranked := RankPoolByAdaptive(&ctrl, now, base, keyOf)
	if ranked[0].Key.KeyID != "claude-1" || ranked[1].Key.KeyID != "claude-2" || ranked[2].Key.KeyID != "or-1" {
		t.Fatalf("unexpected initial order: %+v", ranked)
	}

	// claude-1 hits 402 (exhausted) -> RecordOutcome cools it down -> claude-2 takes over stickily.
	ctrl.RecordOutcome("claude-1", now, Result{Status: http.StatusPaymentRequired})
	ranked = RankPoolByAdaptive(&ctrl, now.Add(time.Second), base, keyOf)
	if ranked[0].Key.KeyID != "claude-2" || ranked[1].Key.KeyID != "or-1" || ranked[2].Key.KeyID != "claude-1" {
		t.Fatalf("expected claude-2 -> or-1 -> claude-1 after claude-1 exhausted, got %s -> %s -> %s",
			ranked[0].Key.KeyID, ranked[1].Key.KeyID, ranked[2].Key.KeyID)
	}

	// claude-2 hits 429 -> openrouter fallback takes over!
	ctrl.RecordOutcome("claude-2", now.Add(time.Second), Result{Status: http.StatusTooManyRequests, RetryAfter: "30"})
	ranked = RankPoolByAdaptive(&ctrl, now.Add(2*time.Second), base, keyOf)
	if ranked[0].Key.KeyID != "or-1" {
		t.Fatalf("expected or-1 fallback when both primary keys cooling down, got %s", ranked[0].Key.KeyID)
	}

	// After claude-2 cooldown elapses (32s), claude-2 is ready for recovery probe ahead of fallback.
	ranked = RankPoolByAdaptive(&ctrl, now.Add(32*time.Second), base, keyOf)
	if ranked[0].Key.KeyID != "claude-2" {
		t.Fatalf("expected claude-2 recovery probe ahead of fallback, got %s", ranked[0].Key.KeyID)
	}
}

func TestAdaptiveAcquireWithOverflow(t *testing.T) {
	var ctrl Adaptive[string]
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	d1, ov1 := ctrl.AcquireWithOverflow("or", now, 1, 1, true)
	if d1 == nil || ov1 {
		t.Fatalf("first acquire should be tracked, not overflow: done=%v ov=%v", d1 != nil, ov1)
	}
	// Window full: without overflow returns nil; with overflow returns untracked callback.
	if d, _ := ctrl.AcquireWithOverflow("or", now, 1, 1, false); d != nil {
		t.Fatal("expected nil when overflow disabled")
	}
	d2, ov2 := ctrl.AcquireWithOverflow("or", now, 1, 1, true)
	if d2 == nil || !ov2 {
		t.Fatalf("expected overflow callback, got done=%v ov=%v", d2 != nil, ov2)
	}
	// Overflow 401 cools down the lane so even overflow refuses while cooling down.
	d2(now.Add(time.Second), Result{Status: http.StatusUnauthorized})
	if d, _ := ctrl.AcquireWithOverflow("or", now.Add(2*time.Second), 1, 1, true); d != nil {
		t.Fatal("cooling-down lane must refuse overflow")
	}
	d1(now.Add(2*time.Second), Result{Status: http.StatusOK})
	if s := ctrl.Snapshot("or", now.Add(2*time.Second)); s.Active != 0 {
		t.Fatalf("active count leaked: %d", s.Active)
	}
}

func TestRecordOutcomePreservesActiveCooldown(t *testing.T) {
	var ctrl Adaptive[string]
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	ctrl.RecordOutcome("k1", now, Result{Status: http.StatusTooManyRequests, RetryAfter: "30"})
	wantUntil := now.Add(30 * time.Second)

	// An out-of-order success from an already-dispatched request arriving before
	// cooldown expiry must not clear the cooldown or reset failures.
	ctrl.RecordOutcome("k1", now.Add(5*time.Second), Result{Status: http.StatusOK})
	snap := ctrl.Snapshot("k1", now.Add(5*time.Second))
	if !snap.Until.Equal(wantUntil) {
		t.Fatalf("cooldown cleared early: got Until=%v, want %v", snap.Until, wantUntil)
	}

	// Once cooldown has elapsed, a success clears it cleanly.
	ctrl.RecordOutcome("k1", wantUntil, Result{Status: http.StatusOK})
	snap = ctrl.Snapshot("k1", wantUntil)
	if !snap.Until.IsZero() {
		t.Fatalf("expected cooldown cleared at/after expiry, got Until=%v", snap.Until)
	}
}
