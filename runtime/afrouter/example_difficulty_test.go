package afrouter_test

import (
	"fmt"
	"time"

	"github.com/omniaura/agentflow/runtime/afrouter"
)

func ExampleDifficultyRouter() {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	router := afrouter.NewDifficultyRouter(afrouter.DifficultyPolicy{
		Rungs: []afrouter.DifficultyRung{
			{Difficulty: 1, Pair: afrouter.ModelPair{Model: "fast-model", Effort: "none"}},
			{Difficulty: 2, Pair: afrouter.ModelPair{Model: "mid-model", Effort: "low"}},
			{Difficulty: 3, Pair: afrouter.ModelPair{Model: "strong-model", Effort: "high"}},
		},
		Profiles: map[string]afrouter.EffortProfile{
			"strong-model": {
				Supported:    []string{"low", "medium", "high"},
				ByDifficulty: map[afrouter.Difficulty]string{1: "low", 2: "medium", 3: "high"},
			},
		},
		CacheTTL:     5 * time.Minute,
		SlidingCache: true,
		Clock:        func() time.Time { return now },
	})

	// Turn 1: hard request starts on strong-model @ high.
	d1 := router.Decide(afrouter.DifficultyRequest{ThreadKey: "thread-1", Difficulty: 3})
	fmt.Printf("turn1: %s@%s (%s)\n", d1.Pair.Model, d1.Pair.Effort, d1.Reason)

	// Turn 2 (1m later, prompt cache hot): simple follow-up keeps strong-model sticky, lowers effort to low.
	now = now.Add(time.Minute)
	d2 := router.Decide(afrouter.DifficultyRequest{ThreadKey: "thread-1", Difficulty: 1})
	fmt.Printf("turn2: %s@%s (%s, hot=%v)\n", d2.Pair.Model, d2.Pair.Effort, d2.Reason, d2.CacheHot)

	// Turn 3 (6m later, prompt cache cold): simple turn switches cleanly to fast-model @ none.
	now = now.Add(6 * time.Minute)
	d3 := router.Decide(afrouter.DifficultyRequest{ThreadKey: "thread-1", Difficulty: 1})
	fmt.Printf("turn3: %s@%s (%s, hot=%v)\n", d3.Pair.Model, d3.Pair.Effort, d3.Reason, d3.CacheHot)

	// Output:
	// turn1: strong-model@high (cold_pick)
	// turn2: strong-model@low (hot_sticky, hot=true)
	// turn3: fast-model@none (cold_pick, hot=false)
}
