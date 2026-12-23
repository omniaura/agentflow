package afrouter_test

import (
	"fmt"
	"net/http"
	"time"

	"github.com/omniaura/agentflow/runtime/afrouter"
)

func ExampleOrderPool() {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	policy := afrouter.PoolPolicy{
		Legs: []afrouter.PoolLeg{
			{ID: "anthropic", Weight: 100, KeyStrategy: afrouter.KeyStrategyDrain},
			{ID: "openrouter", Weight: 1, FallbackOnly: true, Overflow: true},
		},
	}
	keys := []afrouter.PoolKey[string]{
		{LegID: "anthropic", KeyID: "claude-primary", Priority: 10, Item: "claude-primary"},
		{LegID: "anthropic", KeyID: "claude-backup", Priority: 20, Item: "claude-backup"},
		{LegID: "openrouter", KeyID: "or-fallback", Priority: 10, Item: "or-fallback"},
	}

	var ctrl afrouter.Adaptive[string]
	ordered := afrouter.OrderPool(policy, "session-1", keys)
	keyOf := func(c afrouter.PoolCandidate[string]) (string, bool) { return c.Key.KeyID, true }

	// Normal request stays sticky on claude-primary to preserve its prompt cache.
	r1 := afrouter.RankPoolByAdaptive(&ctrl, now, ordered, keyOf)
	fmt.Println("normal:", r1[0].Key.Item)

	// When claude-primary hits a quota/rate limit, traffic drains to claude-backup.
	ctrl.RecordOutcome("claude-primary", now, Result429())
	r2 := afrouter.RankPoolByAdaptive(&ctrl, now.Add(time.Second), ordered, keyOf)
	fmt.Println("drained:", r2[0].Key.Item)

	// Output:
	// normal: claude-primary
	// drained: claude-backup
}

func Result429() afrouter.Result {
	return afrouter.Result{Status: http.StatusTooManyRequests, RetryAfter: "60"}
}
