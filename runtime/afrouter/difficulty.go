package afrouter

import (
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	defaultDifficultyCacheTTL   = 5 * time.Minute
	defaultDifficultyMaxThreads = 50_000
)

// Difficulty represents a single ordered task-difficulty level on a 1..N scale
// (for example, 1=Simple, 2=Standard, 3=Complex, 4=Hard).
type Difficulty int

// ModelPair is an atomic (model, reasoning_effort) routing target. The same
// model at different reasoning levels behaves like a distinct model in quality,
// latency, and cost, so routers select pairs rather than two independent knobs.
type ModelPair struct {
	Model  string `json:"model"`
	Effort string `json:"effort,omitempty"`
}

// EffortProfile describes the ordered reasoning efforts a model supports (from
// least to most reasoning) and optional per-difficulty effort overrides used
// when adjusting reasoning effort on a sticky hot-cache model.
type EffortProfile struct {
	// Supported lists accepted effort spellings in ascending order of reasoning
	// cost (for example: ["low", "medium", "high"] or ["none", "low", "medium", "high"]).
	// When non-empty, selected efforts are clamped to this list so a
	// reasoning-mandatory model never receives an unsupported spelling such as "none".
	Supported []string
	// ByDifficulty maps a turn's effective Difficulty directly to the effort to
	// use on this model while its prompt cache is hot. When absent for a
	// difficulty, the router falls back to clamping the target rung's effort to
	// Supported.
	ByDifficulty map[Difficulty]string
}

// DifficultyRung binds a Difficulty level to its preferred ModelPair.
type DifficultyRung struct {
	Difficulty Difficulty
	Pair       ModelPair
}

// DifficultyPolicy configures a DifficultyRouter.
type DifficultyPolicy struct {
	// Rungs maps difficulties to concrete (model, effort) pairs. The router
	// sorts a copy ascending by Difficulty.
	Rungs []DifficultyRung
	// Profiles optionally describes per-model effort capabilities (supported
	// ladders and hot-cache difficulty-to-effort mappings).
	Profiles map[string]EffortProfile
	// CacheTTL is how long a thread's prompt cache stays hot after a turn on a
	// model. Defaults to 5 minutes when <= 0.
	CacheTTL time.Duration
	// SlidingCache refreshes HotUntil on every turn that stays on the sticky
	// model (matching ephemeral provider prompt caches that refresh on hit).
	// When false, HotUntil stays anchored to the turn that entered the model.
	SlidingCache bool
	// MaxThreads bounds in-memory sticky thread state. Defaults to 50,000 when <= 0.
	MaxThreads int
	// Clock overrides time.Now for deterministic tests.
	Clock func() time.Time
}

// DifficultyRequest describes one turn to route.
type DifficultyRequest struct {
	// ThreadKey identifies the conversation for prompt-cache stickiness. Empty
	// disables sticky tracking for this turn.
	ThreadKey string
	// Difficulty is the turn's requested difficulty level.
	Difficulty Difficulty
	// MaxDifficulty optionally caps the highest difficulty rung this turn may
	// select when > 0.
	MaxDifficulty Difficulty
	// ForceModelChange breaks a hot cache when the caller explicitly requires
	// re-evaluating the model (for example, the user changed their plan/ceiling).
	ForceModelChange bool
	// Usable reports whether model may serve this turn (region, plan, health).
	// Nil means every model is usable.
	Usable func(model string) bool
	// Fallback is used when no configured rung is usable.
	Fallback ModelPair
	// OverrideRungs optionally replaces the policy's rungs for this turn (for
	// example, a TEE ladder or experiment arm) without mutating router state.
	OverrideRungs []DifficultyRung
}

// DifficultyReason explains why a turn received its ModelPair.
type DifficultyReason string

const (
	// DifficultyReasonColdPick means the thread had no hot cache (or cache was
	// bypassed) and picked the target pair for the effective difficulty.
	DifficultyReasonColdPick DifficultyReason = "cold_pick"
	// DifficultyReasonHotSticky means the thread's prompt cache was hot, so the
	// router kept the sticky model and adjusted reasoning effort for this turn.
	DifficultyReasonHotSticky DifficultyReason = "hot_sticky"
	// DifficultyReasonHotReused means the thread's prompt cache was hot and the
	// sticky model already matched the target model (effort may still adjust).
	DifficultyReasonHotReused DifficultyReason = "hot_reused"
	// DifficultyReasonUnavailable means the target or sticky model was unusable
	// and the router stepped down to a lower rung or the fallback pair.
	DifficultyReasonUnavailable DifficultyReason = "unavailable"
)

// DifficultyDecision is the chosen (model, effort) pair and routing telemetry.
type DifficultyDecision struct {
	Pair           ModelPair        `json:"pair"`
	TargetPair     ModelPair        `json:"targetPair"`
	Difficulty     Difficulty       `json:"difficulty"`
	Reason         DifficultyReason `json:"reason"`
	CacheHot       bool             `json:"cacheHot"`
	ModelSwitched  bool             `json:"modelSwitched"`
	EffortAdjusted bool             `json:"effortAdjusted"`
	CacheHotUntil  time.Time        `json:"cacheHotUntil,omitzero"`
}

// ThreadCacheState is the serializable sticky cache record for one thread.
type ThreadCacheState struct {
	Model          string     `json:"model"`
	Effort         string     `json:"effort,omitempty"`
	LastDifficulty Difficulty `json:"lastDifficulty"`
	EnteredAt      time.Time  `json:"enteredAt"`
	LastTurnAt     time.Time  `json:"lastTurnAt"`
	HotUntil       time.Time  `json:"hotUntil"`
}

type threadCacheEntry struct {
	state ThreadCacheState
	gen   uint64
}

// DifficultyRouter maps a single difficulty level onto concrete (model, effort)
// pairs while preserving provider prompt caches: while a thread's cache is hot,
// the router may adjust reasoning effort up or down on the sticky model, but it
// does not switch models unless the sticky model is unusable or explicitly
// forced to change.
type DifficultyRouter struct {
	rungs        []DifficultyRung
	profiles     map[string]EffortProfile
	cacheTTL     time.Duration
	slidingCache bool
	maxThreads   int
	now          func() time.Time

	mu      sync.Mutex
	nextGen uint64
	threads map[string]threadCacheEntry
}

// NewDifficultyRouter constructs a DifficultyRouter from policy.
func NewDifficultyRouter(policy DifficultyPolicy) *DifficultyRouter {
	rungs := normalizeRungs(policy.Rungs)
	profiles := make(map[string]EffortProfile, len(policy.Profiles))
	for model, prof := range policy.Profiles {
		cp := EffortProfile{
			Supported: slices.Clone(prof.Supported),
		}
		if len(prof.ByDifficulty) > 0 {
			cp.ByDifficulty = make(map[Difficulty]string, len(prof.ByDifficulty))
			for d, ef := range prof.ByDifficulty {
				cp.ByDifficulty[d] = ef
			}
		}
		profiles[strings.ToLower(strings.TrimSpace(model))] = cp
	}
	ttl := policy.CacheTTL
	if ttl <= 0 {
		ttl = defaultDifficultyCacheTTL
	}
	maxThreads := policy.MaxThreads
	if maxThreads <= 0 {
		maxThreads = defaultDifficultyMaxThreads
	}
	clock := policy.Clock
	if clock == nil {
		clock = time.Now
	}
	return &DifficultyRouter{
		rungs:        rungs,
		profiles:     profiles,
		cacheTTL:     ttl,
		slidingCache: policy.SlidingCache,
		maxThreads:   maxThreads,
		now:          clock,
		threads:      make(map[string]threadCacheEntry),
	}
}

// Decide selects a concrete ModelPair for req and updates sticky cache state.
func (r *DifficultyRouter) Decide(req DifficultyRequest) DifficultyDecision {
	now := r.now()
	rungs := r.rungs
	if len(req.OverrideRungs) > 0 {
		rungs = normalizeRungs(req.OverrideRungs)
	}

	effDiff := req.Difficulty
	if req.MaxDifficulty > 0 && effDiff > req.MaxDifficulty {
		effDiff = req.MaxDifficulty
	}

	prev, prevGen, hasPrev := r.getState(req.ThreadKey, now)
	cacheHot := hasPrev && !now.After(prev.HotUntil)

	targetPair, targetAsPlanned := selectPair(rungs, effDiff, req.Usable, req.Fallback)
	targetPair.Effort = r.clampEffort(targetPair.Model, targetPair.Effort)

	var (
		chosen         ModelPair
		reason         DifficultyReason
		modelSwitched  bool
		effortAdjusted bool
	)

	if cacheHot && !req.ForceModelChange && isUsable(prev.Model, req.Usable) && r.modelAllowedInActiveLadder(rungs, prev.Model, req.MaxDifficulty, req.Fallback.Model, len(req.OverrideRungs) > 0) {
		chosen = ModelPair{
			Model:  prev.Model,
			Effort: r.effortForHotModel(prev.Model, effDiff, targetPair.Effort),
		}
		effortAdjusted = chosen.Effort != prev.Effort
		if prev.Model == targetPair.Model {
			reason = DifficultyReasonHotReused
		} else {
			reason = DifficultyReasonHotSticky
		}
	} else {
		chosen = targetPair
		if !targetAsPlanned {
			reason = DifficultyReasonUnavailable
		} else {
			reason = DifficultyReasonColdPick
		}
		if hasPrev && prev.Model != "" && prev.Model != chosen.Model {
			modelSwitched = true
		}
		if hasPrev && prev.Model == chosen.Model && prev.Effort != chosen.Effort {
			effortAdjusted = true
		}
	}

	hotUntil := r.updateState(req.ThreadKey, chosen, effDiff, prev, prevGen, hasPrev && cacheHot && !modelSwitched, now)

	return DifficultyDecision{
		Pair:           chosen,
		TargetPair:     targetPair,
		Difficulty:     effDiff,
		Reason:         reason,
		CacheHot:       cacheHot,
		ModelSwitched:  modelSwitched,
		EffortAdjusted: effortAdjusted,
		CacheHotUntil:  hotUntil,
	}
}

// State returns the current sticky cache state for threadKey, if any and not expired.
func (r *DifficultyRouter) State(threadKey string) (ThreadCacheState, bool) {
	st, _, ok := r.getState(threadKey, r.now())
	return st, ok
}

// Restore loads a persisted ThreadCacheState for threadKey (no-op if empty or expired).
func (r *DifficultyRouter) Restore(threadKey string, state ThreadCacheState) {
	if threadKey == "" || state.Model == "" {
		return
	}
	now := r.now()
	if now.After(state.HotUntil) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.threads[threadKey]; !exists {
		r.evictIfFullLocked(now)
	}
	r.nextGen++
	r.threads[threadKey] = threadCacheEntry{state: state, gen: r.nextGen}
}

// Clear removes sticky cache state for threadKey.
func (r *DifficultyRouter) Clear(threadKey string) {
	if threadKey == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.threads, threadKey)
}

func (r *DifficultyRouter) getState(threadKey string, now time.Time) (ThreadCacheState, uint64, bool) {
	if threadKey == "" {
		return ThreadCacheState{}, 0, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.threads[threadKey]
	if !ok {
		return ThreadCacheState{}, 0, false
	}
	if now.After(entry.state.HotUntil) {
		delete(r.threads, threadKey)
		return ThreadCacheState{}, 0, false
	}
	return entry.state, entry.gen, true
}

func (r *DifficultyRouter) updateState(threadKey string, chosen ModelPair, diff Difficulty, prev ThreadCacheState, prevGen uint64, stayedHot bool, now time.Time) time.Time {
	if threadKey == "" || chosen.Model == "" {
		return time.Time{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if cur, exists := r.threads[threadKey]; exists {
		// Reject a stale concurrent commit whenever another decision or Restore
		// has already advanced this thread's generation (including equal-timestamp
		// overlaps or Clear+Restore) or recorded a later timestamp.
		if cur.gen != prevGen || cur.state.LastTurnAt.After(now) {
			return cur.state.HotUntil
		}
	} else {
		if prevGen != 0 {
			return time.Time{}
		}
		r.evictIfFullLocked(now)
	}

	enteredAt := now
	hotUntil := now.Add(r.cacheTTL)
	if stayedHot && prev.Model == chosen.Model {
		enteredAt = prev.EnteredAt
		if !r.slidingCache {
			hotUntil = prev.HotUntil
		}
	}
	if cur, exists := r.threads[threadKey]; exists && cur.state.Model == chosen.Model && cur.state.HotUntil.After(hotUntil) {
		hotUntil = cur.state.HotUntil
	}
	r.nextGen++
	r.threads[threadKey] = threadCacheEntry{
		state: ThreadCacheState{
			Model:          chosen.Model,
			Effort:         chosen.Effort,
			LastDifficulty: diff,
			EnteredAt:      enteredAt,
			LastTurnAt:     now,
			HotUntil:       hotUntil,
		},
		gen: r.nextGen,
	}
	return hotUntil
}

func (r *DifficultyRouter) evictIfFullLocked(now time.Time) {
	if len(r.threads) < r.maxThreads {
		return
	}
	var (
		oldestKey      string
		oldestHotUntil time.Time
	)
	for k, v := range r.threads {
		if now.After(v.state.HotUntil) {
			delete(r.threads, k)
			continue
		}
		if oldestKey == "" || v.state.HotUntil.Before(oldestHotUntil) {
			oldestKey = k
			oldestHotUntil = v.state.HotUntil
		}
	}
	if len(r.threads) >= r.maxThreads && oldestKey != "" {
		delete(r.threads, oldestKey)
	}
}

func (r *DifficultyRouter) effortForHotModel(model string, diff Difficulty, fallbackEffort string) string {
	prof, ok := r.profiles[strings.ToLower(strings.TrimSpace(model))]
	if ok {
		if mapped, exists := prof.ByDifficulty[diff]; exists && mapped != "" {
			return clampEffortToSupported(mapped, prof.Supported)
		}
		return clampEffortToSupported(fallbackEffort, prof.Supported)
	}
	return fallbackEffort
}

func (r *DifficultyRouter) clampEffort(model, requested string) string {
	prof, ok := r.profiles[strings.ToLower(strings.TrimSpace(model))]
	if !ok || len(prof.Supported) == 0 {
		return requested
	}
	return clampEffortToSupported(requested, prof.Supported)
}

// modelAllowedInActiveLadder reports whether a sticky model may be retained
// under the active rungs, MaxDifficulty cap, and fallback model. When
// maxDiff > 0 or overrideActive is true, a model absent from rungs is only
// allowed if it matches the request's explicit fallbackModel.
func (r *DifficultyRouter) modelAllowedInActiveLadder(rungs []DifficultyRung, model string, maxDiff Difficulty, fallbackModel string, overrideActive bool) bool {
	if len(rungs) == 0 {
		return fallbackModel != "" && model == fallbackModel
	}
	if maxDiff <= 0 && !overrideActive {
		return true
	}
	for _, rung := range rungs {
		if rung.Pair.Model == model {
			if maxDiff <= 0 || rung.Difficulty <= maxDiff {
				return true
			}
		}
	}
	return fallbackModel != "" && model == fallbackModel
}

func selectPair(rungs []DifficultyRung, diff Difficulty, usable func(string) bool, fallback ModelPair) (ModelPair, bool) {
	if len(rungs) == 0 {
		return fallback, false
	}
	// Find the highest rung with Difficulty <= diff; if diff is below the lowest
	// rung, clamp to rungs[0].
	targetIdx := 0
	for i, rung := range rungs {
		if rung.Difficulty <= diff {
			targetIdx = i
		} else {
			break
		}
	}
	// Walk down from targetIdx until a usable model is found.
	for i := targetIdx; i >= 0; i-- {
		if isUsable(rungs[i].Pair.Model, usable) {
			return rungs[i].Pair, i == targetIdx
		}
	}
	if fallback.Model != "" {
		return fallback, false
	}
	return ModelPair{}, false
}

func isUsable(model string, usable func(string) bool) bool {
	if strings.TrimSpace(model) == "" {
		return false
	}
	return usable == nil || usable(model)
}

func normalizeRungs(in []DifficultyRung) []DifficultyRung {
	out := slices.Clone(in)
	slices.SortStableFunc(out, func(a, b DifficultyRung) int {
		switch {
		case a.Difficulty < b.Difficulty:
			return -1
		case a.Difficulty > b.Difficulty:
			return 1
		default:
			return 0
		}
	})
	return out
}

// standardEffortOrder orders common effort spellings from least to most reasoning.
var standardEffortOrder = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

func clampEffortToSupported(requested string, supported []string) string {
	req := strings.ToLower(strings.TrimSpace(requested))
	if req == "" || len(supported) == 0 {
		return req
	}
	if slices.Contains(supported, req) {
		return req
	}
	reqIdx := slices.Index(standardEffortOrder, req)
	if reqIdx < 0 {
		return supported[0]
	}
	best := supported[0]
	bestDist := effortDistance(best, reqIdx)
	for _, cand := range supported[1:] {
		if d := effortDistance(cand, reqIdx); d < bestDist {
			best = cand
			bestDist = d
		}
	}
	return best
}

func effortDistance(effort string, targetIdx int) int {
	idx := slices.Index(standardEffortOrder, strings.ToLower(strings.TrimSpace(effort)))
	if idx < 0 {
		return len(standardEffortOrder)
	}
	d := idx - targetIdx
	if d < 0 {
		return -d
	}
	return d
}
