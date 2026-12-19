package afrouter

import (
	"sync"
	"testing"
	"time"
)

func testDifficultyPolicy(clock func() time.Time, sliding bool) DifficultyPolicy {
	return DifficultyPolicy{
		Rungs: []DifficultyRung{
			{Difficulty: 1, Pair: ModelPair{Model: "vendor/fast", Effort: "none"}},
			{Difficulty: 2, Pair: ModelPair{Model: "vendor/fast", Effort: "low"}},
			{Difficulty: 3, Pair: ModelPair{Model: "vendor/mid", Effort: "low"}},
			{Difficulty: 4, Pair: ModelPair{Model: "vendor/strong", Effort: "high"}},
		},
		Profiles: map[string]EffortProfile{
			"vendor/fast": {
				Supported: []string{"none", "low", "medium", "high"},
				ByDifficulty: map[Difficulty]string{
					1: "none",
					2: "low",
					3: "medium",
					4: "high",
				},
			},
			"vendor/mid": {
				// Reasoning-mandatory model: "none" is unsupported and clamps to "low".
				Supported: []string{"low", "medium", "high"},
				ByDifficulty: map[Difficulty]string{
					1: "low",
					2: "low",
					3: "medium",
					4: "high",
				},
			},
			"vendor/strong": {
				Supported: []string{"low", "medium", "high", "xhigh"},
				ByDifficulty: map[Difficulty]string{
					1: "low",
					2: "low",
					3: "medium",
					4: "high",
				},
			},
		},
		CacheTTL:     5 * time.Minute,
		SlidingCache: sliding,
		Clock:        clock,
	}
}

func TestDifficultyRouterColdPick(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	r := NewDifficultyRouter(testDifficultyPolicy(func() time.Time { return now }, true))

	cases := []struct {
		name       string
		diff       Difficulty
		maxDiff    Difficulty
		wantModel  string
		wantEffort string
		wantReason DifficultyReason
	}{
		{"simple", 1, 0, "vendor/fast", "none", DifficultyReasonColdPick},
		{"standard", 2, 0, "vendor/fast", "low", DifficultyReasonColdPick},
		{"complex", 3, 0, "vendor/mid", "low", DifficultyReasonColdPick},
		{"hard", 4, 0, "vendor/strong", "high", DifficultyReasonColdPick},
		{"capped by maxDifficulty", 4, 3, "vendor/mid", "low", DifficultyReasonColdPick},
		{"below lowest rung clamps", 0, 0, "vendor/fast", "none", DifficultyReasonColdPick},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := r.Decide(DifficultyRequest{Difficulty: tc.diff, MaxDifficulty: tc.maxDiff})
			if d.Pair.Model != tc.wantModel || d.Pair.Effort != tc.wantEffort || d.Reason != tc.wantReason {
				t.Fatalf("Decide = %+v, want model=%s effort=%s reason=%s", d, tc.wantModel, tc.wantEffort, tc.wantReason)
			}
			if d.CacheHot || d.ModelSwitched {
				t.Fatalf("cold pick without ThreadKey must not be CacheHot/ModelSwitched: %+v", d)
			}
		})
	}
}

func TestDifficultyRouterStickyModelAdjustsEffortWhileHot(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	r := NewDifficultyRouter(testDifficultyPolicy(func() time.Time { return now }, true))

	// Turn 1: hard turn opens on vendor/strong @ high.
	d1 := r.Decide(DifficultyRequest{ThreadKey: "t1", Difficulty: 4})
	if d1.Pair != (ModelPair{Model: "vendor/strong", Effort: "high"}) || d1.Reason != DifficultyReasonColdPick {
		t.Fatalf("turn 1 = %+v", d1)
	}

	// Turn 2 (2m later, cache hot): simple follow-up MUST NOT switch model,
	// and MUST step effort down to vendor/strong's floor ("low", not "none").
	now = now.Add(2 * time.Minute)
	d2 := r.Decide(DifficultyRequest{ThreadKey: "t1", Difficulty: 1})
	if d2.Pair != (ModelPair{Model: "vendor/strong", Effort: "low"}) {
		t.Fatalf("turn 2 pair = %+v, want vendor/strong@low", d2.Pair)
	}
	if !d2.CacheHot || d2.ModelSwitched || !d2.EffortAdjusted || d2.Reason != DifficultyReasonHotSticky {
		t.Fatalf("turn 2 metadata = %+v, want hot sticky with effort adjusted", d2)
	}

	// Turn 3 (4m later -> 6m after turn 1, still inside sliding 5m window from turn 2):
	// hard follow-up steps effort back UP to "high" on the same hot model.
	now = now.Add(4 * time.Minute)
	d3 := r.Decide(DifficultyRequest{ThreadKey: "t1", Difficulty: 4})
	if d3.Pair != (ModelPair{Model: "vendor/strong", Effort: "high"}) || !d3.CacheHot || d3.ModelSwitched || !d3.EffortAdjusted || d3.Reason != DifficultyReasonHotReused {
		t.Fatalf("turn 3 = %+v, want hot reused vendor/strong@high", d3)
	}

	// Turn 4 (6m later -> cache cold): simple turn now switches cleanly to vendor/fast@none.
	now = now.Add(6 * time.Minute)
	d4 := r.Decide(DifficultyRequest{ThreadKey: "t1", Difficulty: 1})
	if d4.Pair != (ModelPair{Model: "vendor/fast", Effort: "none"}) || d4.CacheHot || d4.Reason != DifficultyReasonColdPick {
		t.Fatalf("turn 4 = %+v, want cold switch to vendor/fast@none", d4)
	}
}

func TestDifficultyRouterFixedWindowDoesNotExtendIndefinitely(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	r := NewDifficultyRouter(testDifficultyPolicy(func() time.Time { return now }, false))

	r.Decide(DifficultyRequest{ThreadKey: "t2", Difficulty: 4})
	now = now.Add(3 * time.Minute)
	d2 := r.Decide(DifficultyRequest{ThreadKey: "t2", Difficulty: 1})
	if d2.Pair.Model != "vendor/strong" || !d2.CacheHot {
		t.Fatalf("turn 2 should stay hot on vendor/strong: %+v", d2)
	}
	// 3m + 3m = 6m past turn 1 -> fixed 5m window expired despite turn 2.
	now = now.Add(3 * time.Minute)
	d3 := r.Decide(DifficultyRequest{ThreadKey: "t2", Difficulty: 1})
	if d3.Pair.Model != "vendor/fast" || d3.CacheHot {
		t.Fatalf("turn 3 should be cold after fixed TTL: %+v", d3)
	}
}

func TestDifficultyRouterClampsMandatoryReasoningAndRespectsUsability(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	policy := testDifficultyPolicy(func() time.Time { return now }, true)
	// Simulate a rung misconfigured with "none" on a reasoning-mandatory model.
	policy.Rungs = []DifficultyRung{
		{Difficulty: 1, Pair: ModelPair{Model: "vendor/mid", Effort: "none"}},
		{Difficulty: 4, Pair: ModelPair{Model: "vendor/strong", Effort: "high"}},
	}
	r := NewDifficultyRouter(policy)

	d := r.Decide(DifficultyRequest{ThreadKey: "t3", Difficulty: 1})
	if d.Pair.Model != "vendor/mid" || d.Pair.Effort != "low" {
		t.Fatalf("mandatory reasoning model must clamp none->low, got %+v", d.Pair)
	}

	// Unusable strong model steps down to mid and marks ReasonUnavailable.
	d2 := r.Decide(DifficultyRequest{
		Difficulty: 4,
		Usable:     func(m string) bool { return m != "vendor/strong" },
	})
	if d2.Pair.Model != "vendor/mid" || d2.Reason != DifficultyReasonUnavailable {
		t.Fatalf("unusable strong model should step down: %+v", d2)
	}

	// Lowering MaxDifficulty below sticky model releases sticky lock.
	r.Decide(DifficultyRequest{ThreadKey: "t4", Difficulty: 4})
	d3 := r.Decide(DifficultyRequest{ThreadKey: "t4", Difficulty: 4, MaxDifficulty: 2})
	if d3.Pair.Model != "vendor/mid" || !d3.ModelSwitched {
		t.Fatalf("lowering MaxDifficulty should leave vendor/strong, got %+v", d3)
	}
}

func TestDifficultyRouterRestoreAndClear(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	r := NewDifficultyRouter(testDifficultyPolicy(func() time.Time { return now }, true))

	d1 := r.Decide(DifficultyRequest{ThreadKey: "t5", Difficulty: 3})
	st, ok := r.State("t5")
	if !ok || st.Model != d1.Pair.Model {
		t.Fatalf("State = %+v, %v", st, ok)
	}

	r2 := NewDifficultyRouter(testDifficultyPolicy(func() time.Time { return now }, true))
	r2.Restore("t5", st)
	d2 := r2.Decide(DifficultyRequest{ThreadKey: "t5", Difficulty: 1})
	if d2.Pair.Model != "vendor/mid" || !d2.CacheHot {
		t.Fatalf("restored router did not preserve hot sticky model: %+v", d2)
	}

	r2.Clear("t5")
	if _, ok := r2.State("t5"); ok {
		t.Fatal("Clear did not remove thread state")
	}
}

func TestDifficultyRouterCapacityEvictsSingleOldestEntry(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	policy := testDifficultyPolicy(func() time.Time { return now }, true)
	policy.MaxThreads = 2
	r := NewDifficultyRouter(policy)

	r.Decide(DifficultyRequest{ThreadKey: "t-old", Difficulty: 3})
	now = now.Add(time.Minute)
	r.Decide(DifficultyRequest{ThreadKey: "t-mid", Difficulty: 4})
	now = now.Add(time.Minute)
	r.Decide(DifficultyRequest{ThreadKey: "t-new", Difficulty: 2})

	if _, ok := r.State("t-old"); ok {
		t.Fatal("expected oldest entry t-old to be evicted at MaxThreads=2")
	}
	if _, ok := r.State("t-mid"); !ok {
		t.Fatal("expected active entry t-mid to survive single-entry eviction")
	}
	if _, ok := r.State("t-new"); !ok {
		t.Fatal("expected newest entry t-new to be stored")
	}
}

func TestDifficultyRouterAllRungsUnusableWithoutFallbackReturnsEmptyPair(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	r := NewDifficultyRouter(testDifficultyPolicy(func() time.Time { return now }, true))

	d := r.Decide(DifficultyRequest{
		ThreadKey:  "t-none",
		Difficulty: 3,
		Usable:     func(string) bool { return false },
	})
	if d.Pair.Model != "" || d.Reason != DifficultyReasonUnavailable {
		t.Fatalf("all unusable without fallback = %+v, want empty model + unavailable", d)
	}
	if _, ok := r.State("t-none"); ok {
		t.Fatal("empty unusable decision must not be stored as sticky state")
	}
}

func TestDifficultyRouterOverrideRungsRespectCapAndDoNotKeepBaseModel(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	r := NewDifficultyRouter(testDifficultyPolicy(func() time.Time { return now }, true))

	// Prime sticky state on base ladder's vendor/strong.
	r.Decide(DifficultyRequest{ThreadKey: "t-ov", Difficulty: 4})

	override := []DifficultyRung{
		{Difficulty: 1, Pair: ModelPair{Model: "tee/fast", Effort: "low"}},
		{Difficulty: 2, Pair: ModelPair{Model: "tee/mid", Effort: "medium"}},
	}
	d := r.Decide(DifficultyRequest{
		ThreadKey:     "t-ov",
		Difficulty:    4,
		MaxDifficulty: 2,
		OverrideRungs: override,
	})
	if d.Pair.Model != "tee/mid" || !d.ModelSwitched {
		t.Fatalf("override capped request = %+v, want switch to tee/mid", d)
	}
}

func TestDifficultyRouterConcurrentSlidingCachePreservesNewerRefresh(t *testing.T) {
	base := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	tOlder := base.Add(1 * time.Minute)
	tNewer := base.Add(3 * time.Minute)

	var mu sync.Mutex
	curNow := base
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curNow
	}
	setNow := func(ts time.Time) {
		mu.Lock()
		curNow = ts
		mu.Unlock()
	}
	r := NewDifficultyRouter(testDifficultyPolicy(clock, true))
	r.Decide(DifficultyRequest{ThreadKey: "t-race", Difficulty: 4})

	// Simulate an overlapping older call whose snapshot was taken at tOlder but
	// whose Usable callback stalls until after a newer call at tNewer commits.
	enteredOlder := make(chan struct{})
	releaseOlder := make(chan struct{})
	olderDone := make(chan DifficultyDecision, 1)
	var enterOnce sync.Once

	setNow(tOlder)
	go func() {
		olderDone <- r.Decide(DifficultyRequest{
			ThreadKey:  "t-race",
			Difficulty: 1,
			Usable: func(string) bool {
				enterOnce.Do(func() { close(enteredOlder) })
				<-releaseOlder
				return true
			},
		})
	}()
	<-enteredOlder

	// Newer call runs and commits while older call is paused in Usable.
	setNow(tNewer)
	dNewer := r.Decide(DifficultyRequest{ThreadKey: "t-race", Difficulty: 4})
	wantHotUntil := tNewer.Add(5 * time.Minute)
	if !dNewer.CacheHotUntil.Equal(wantHotUntil) {
		t.Fatalf("newer CacheHotUntil = %v, want %v", dNewer.CacheHotUntil, wantHotUntil)
	}

	close(releaseOlder)
	<-olderDone

	st, ok := r.State("t-race")
	if !ok || !st.HotUntil.Equal(wantHotUntil) {
		t.Fatalf("state after out-of-order commit = %+v (ok=%v), want HotUntil=%v preserved", st, ok, wantHotUntil)
	}
}

func TestDifficultyRouterEqualTimestampStaleCommitRejected(t *testing.T) {
	fixedNow := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	r := NewDifficultyRouter(testDifficultyPolicy(func() time.Time { return fixedNow }, true))

	// Both overlapping calls observe an empty thread at the exact same timestamp.
	// The first call pauses inside Usable while the second commits a D4 model.
	// When the first (D1) resumes and attempts to commit, the generation guard
	// must reject the stale commit rather than overwriting vendor/strong with vendor/fast.
	enteredFirst := make(chan struct{})
	releaseFirst := make(chan struct{})
	firstDone := make(chan DifficultyDecision, 1)
	var enterOnce sync.Once

	go func() {
		firstDone <- r.Decide(DifficultyRequest{
			ThreadKey:  "t-eq",
			Difficulty: 1,
			Usable: func(string) bool {
				enterOnce.Do(func() { close(enteredFirst) })
				<-releaseFirst
				return true
			},
		})
	}()
	<-enteredFirst

	dNewer := r.Decide(DifficultyRequest{ThreadKey: "t-eq", Difficulty: 4})
	if dNewer.Pair.Model != "vendor/strong" {
		t.Fatalf("newer commit = %+v, want vendor/strong", dNewer)
	}

	close(releaseFirst)
	<-firstDone

	st, ok := r.State("t-eq")
	if !ok || st.Model != "vendor/strong" || st.LastDifficulty != 4 {
		t.Fatalf("state after equal-timestamp stale commit = %+v (ok=%v), want vendor/strong (D4) preserved", st, ok)
	}
}

func TestDifficultyRouterClearAndRestoreRejectsStaleCommit(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	r := NewDifficultyRouter(testDifficultyPolicy(func() time.Time { return now }, true))
	r.Decide(DifficultyRequest{ThreadKey: "t-cr", Difficulty: 1})

	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan DifficultyDecision, 1)
	var enterOnce sync.Once

	go func() {
		done <- r.Decide(DifficultyRequest{
			ThreadKey:  "t-cr",
			Difficulty: 2,
			Usable: func(string) bool {
				enterOnce.Do(func() { close(entered) })
				<-release
				return true
			},
		})
	}()
	<-entered

	// Delete and recreate with an older LastTurnAt while Decide is paused.
	r.Clear("t-cr")
	restored := ThreadCacheState{
		Model:          "vendor/strong",
		Effort:         "high",
		LastDifficulty: 4,
		EnteredAt:      now.Add(-2 * time.Minute),
		LastTurnAt:     now.Add(-1 * time.Minute),
		HotUntil:       now.Add(4 * time.Minute),
	}
	r.Restore("t-cr", restored)

	close(release)
	<-done

	st, ok := r.State("t-cr")
	if !ok || st.Model != "vendor/strong" || st.Effort != "high" {
		t.Fatalf("state after Clear+Restore = %+v (ok=%v), want restored vendor/strong@high preserved", st, ok)
	}
}

func TestDifficultyRouterClearRejectsStaleRecreate(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	r := NewDifficultyRouter(testDifficultyPolicy(func() time.Time { return now }, true))
	r.Decide(DifficultyRequest{ThreadKey: "t-clr", Difficulty: 4})

	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan DifficultyDecision, 1)
	var enterOnce sync.Once

	go func() {
		done <- r.Decide(DifficultyRequest{
			ThreadKey:  "t-clr",
			Difficulty: 2,
			Usable: func(string) bool {
				enterOnce.Do(func() { close(entered) })
				<-release
				return true
			},
		})
	}()
	<-entered

	r.Clear("t-clr")
	close(release)
	<-done

	if st, ok := r.State("t-clr"); ok {
		t.Fatalf("stale commit recreated cleared thread state: %+v", st)
	}
}
