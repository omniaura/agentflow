package afrouter

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// KeyStrategy selects how multiple keys within the same provider leg are
// ordered. Drain is the default: keep traffic sticky on the highest-priority
// key so prompt caches stay warm, draining to the next key only when the
// primary key is exhausted, rate-limited, or cooling down.
type KeyStrategy string

const (
	KeyStrategyDrain    KeyStrategy = "drain"
	KeyStrategyWeighted KeyStrategy = "weighted"
)

// ValidKeyStrategy reports whether s is empty (defaults to drain) or a known strategy.
func ValidKeyStrategy(s KeyStrategy) bool {
	return s == "" || s == KeyStrategyDrain || s == KeyStrategyWeighted
}

// MaxLaneLimit bounds an adaptive concurrency ceiling.
const MaxLaneLimit = 4096

// LaneLimit defines an adaptive in-flight concurrency window for one leg.
type LaneLimit struct {
	Initial int `json:"initial"`
	Ceiling int `json:"ceiling"`
}

// Validate checks that 1 <= Initial <= Ceiling <= MaxLaneLimit.
func (l LaneLimit) Validate() error {
	if l.Initial < 1 || l.Ceiling < l.Initial || l.Ceiling > MaxLaneLimit {
		return fmt.Errorf("concurrency limits need 1 <= initial <= ceiling <= %d", MaxLaneLimit)
	}
	return nil
}

// PoolLeg describes one provider leg in a two-layer routing pool.
//
// Layer 1 (across legs): legs are grouped by (FallbackOnly, Tier). Within each
// group, legs with positive Weight are ordered deterministically per session
// using Efraimidis-Spirakis weighted rendezvous hashing (-ln(u)/weight), so a
// session stays sticky to its chosen provider leg while aggregate traffic
// converges to the configured weights.
//
// Layer 2 (within a leg): keys belonging to a leg are ordered by KeyStrategy
// (default "drain": ascending Priority so prompt caches stay warm on the
// primary key until it drains or cools down; opt-in "weighted" for weighted
// session distribution across keys).
type PoolLeg struct {
	ID           string      `json:"id"`
	Weight       int         `json:"weight"`
	Tier         int         `json:"tier,omitzero"`
	FallbackOnly bool        `json:"fallbackOnly,omitzero"`
	KeyStrategy  KeyStrategy `json:"keyStrategy,omitempty"`
	Concurrency  *LaneLimit  `json:"concurrency,omitempty"`
	Overflow     bool        `json:"overflow,omitzero"`
}

// EffectiveKeyStrategy returns the leg's key strategy, defaulting to drain.
func (l PoolLeg) EffectiveKeyStrategy() KeyStrategy {
	if l.KeyStrategy == "" {
		return KeyStrategyDrain
	}
	return l.KeyStrategy
}

// PoolPolicy configures a multi-provider, multi-key routing pool.
type PoolPolicy struct {
	Legs []PoolLeg `json:"legs"`
}

// Validate verifies that the pool policy is well-formed and has at least one
// active primary leg.
func (p PoolPolicy) Validate() error {
	if len(p.Legs) == 0 {
		return errors.New("pool requires at least one leg")
	}
	seen := make(map[string]struct{}, len(p.Legs))
	hasPrimary := false
	for _, leg := range p.Legs {
		id := strings.TrimSpace(leg.ID)
		if id == "" {
			return errors.New("pool leg id is required")
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("duplicate pool leg id %q", id)
		}
		seen[id] = struct{}{}
		if leg.Weight < 0 || leg.Weight > 10000 {
			return fmt.Errorf("pool leg %q weight must be between 0 and 10000", id)
		}
		if leg.Tier < 0 || leg.Tier > 1000 {
			return fmt.Errorf("pool leg %q tier must be between 0 and 1000", id)
		}
		if !ValidKeyStrategy(leg.KeyStrategy) {
			return fmt.Errorf("pool leg %q has unknown keyStrategy %q", id, leg.KeyStrategy)
		}
		if leg.Concurrency != nil {
			if err := leg.Concurrency.Validate(); err != nil {
				return fmt.Errorf("pool leg %q: %w", id, err)
			}
		}
		if !leg.FallbackOnly && leg.Weight > 0 {
			hasPrimary = true
		}
	}
	if !hasPrimary {
		return errors.New("pool requires at least one primary (non-fallback) leg with positive weight")
	}
	return nil
}

// Leg looks up a leg by ID.
func (p PoolPolicy) Leg(id string) (PoolLeg, bool) {
	for _, leg := range p.Legs {
		if leg.ID == id {
			return leg, true
		}
	}
	return PoolLeg{}, false
}

// PoolKey binds one concrete credential/route to a leg in a pool.
type PoolKey[T any] struct {
	LegID    string
	KeyID    string
	Priority int
	Weight   int
	Item     T
}

// PoolCandidate pairs an ordered PoolKey with the PoolLeg that admitted it.
type PoolCandidate[T any] struct {
	Leg PoolLeg
	Key PoolKey[T]
}

// OrderDrainKeys orders keys for sticky priority-drain: lowest Priority first,
// breaking ties by KeyID so prompt caches stay hot on the primary key.
func OrderDrainKeys[T any](keys []PoolKey[T]) []PoolKey[T] {
	out := slices.Clone(keys)
	slices.SortStableFunc(out, func(a, b PoolKey[T]) int {
		if a.Priority != b.Priority {
			if a.Priority < b.Priority {
				return -1
			}
			return 1
		}
		return strings.Compare(a.KeyID, b.KeyID)
	})
	return out
}

// OrderPool produces the deterministic session-sticky candidate order for a
// two-layer pool: weighted/tiered across provider legs, and priority-drain
// (or opt-in weighted) across keys within each leg.
//
// Primary legs with Weight <= 0 are treated as disabled (weight 0). FallbackOnly
// legs with Weight <= 0 default to weight 1 so fallback ordering stays defined.
func OrderPool[T any](policy PoolPolicy, session string, keys []PoolKey[T]) []PoolCandidate[T] {
	byLeg := make(map[string][]PoolKey[T], len(policy.Legs))
	for _, k := range keys {
		byLeg[k.LegID] = append(byLeg[k.LegID], k)
	}

	type scoredLeg struct {
		leg   PoolLeg
		score float64
	}
	active := make([]scoredLeg, 0, len(policy.Legs))
	for _, leg := range policy.Legs {
		if len(byLeg[leg.ID]) == 0 {
			continue
		}
		w := leg.Weight
		if !leg.FallbackOnly && w <= 0 {
			continue
		}
		if leg.FallbackOnly && w <= 0 {
			w = 1
		}
		active = append(active, scoredLeg{
			leg:   leg,
			score: weightedScore(session+"\x00"+leg.ID, w),
		})
	}
	slices.SortFunc(active, func(a, b scoredLeg) int {
		if a.leg.FallbackOnly != b.leg.FallbackOnly {
			if !a.leg.FallbackOnly {
				return -1
			}
			return 1
		}
		if a.leg.Tier != b.leg.Tier {
			if a.leg.Tier < b.leg.Tier {
				return -1
			}
			return 1
		}
		if a.score < b.score {
			return -1
		}
		if a.score > b.score {
			return 1
		}
		return strings.Compare(a.leg.ID, b.leg.ID)
	})

	out := make([]PoolCandidate[T], 0, len(keys))
	for _, sl := range active {
		orderedKeys := orderLegKeys(sl.leg, session, byLeg[sl.leg.ID])
		for _, k := range orderedKeys {
			out = append(out, PoolCandidate[T]{Leg: sl.leg, Key: k})
		}
	}
	return out
}

func orderLegKeys[T any](leg PoolLeg, session string, keys []PoolKey[T]) []PoolKey[T] {
	if leg.EffectiveKeyStrategy() != KeyStrategyWeighted {
		return OrderDrainKeys(keys)
	}
	type scoredKey struct {
		key   PoolKey[T]
		score float64
	}
	scored := make([]scoredKey, 0, len(keys))
	for _, k := range keys {
		w := max(1, k.Weight)
		scored = append(scored, scoredKey{
			key:   k,
			score: weightedScore(session+"\x00"+leg.ID+"\x00"+k.KeyID, w),
		})
	}
	slices.SortFunc(scored, func(a, b scoredKey) int {
		if a.score < b.score {
			return -1
		}
		if a.score > b.score {
			return 1
		}
		if a.key.Priority != b.key.Priority {
			if a.key.Priority < b.key.Priority {
				return -1
			}
			return 1
		}
		return strings.Compare(a.key.KeyID, b.key.KeyID)
	})
	out := make([]PoolKey[T], len(scored))
	for i, s := range scored {
		out[i] = s.key
	}
	return out
}

func weightedScore(seed string, weight int) float64 {
	sum := sha256.Sum256([]byte(seed))
	u := (float64(binary.BigEndian.Uint64(sum[:8])>>11) + 1) / (float64(uint64(1)<<53) + 1)
	return -math.Log(u) / float64(weight)
}

// adaptiveHealthTier classifies a route's live adaptive state:
//   - 0: healthy or ready for a single recovery probe
//   - 1: degraded (high error rate or sustained slowness)
//   - 2: concurrency window saturated
//   - 3: cooling down or recovery probe already in flight
func adaptiveHealthTier(s Stats, now time.Time) int {
	switch {
	case s.Until.After(now) || s.Probing:
		return 3
	case s.Limit > 0 && s.Active >= s.Limit:
		return 2
	case !s.Until.IsZero():
		return 0 // cooldown elapsed: permit a recovery probe
	case s.Samples >= 5 && (s.Quality < 0.8 || (s.Latency > 30*time.Second && s.Rate < 10)):
		return 1
	default:
		return 0
	}
}

// RankByAdaptive stably orders items by live Adaptive health tier, preserving
// the caller's priority or weighted order among equally healthy items.
func RankByAdaptive[K comparable, T any](ctrl *Adaptive[K], now time.Time, items []T, keyOf func(T) (K, bool)) []T {
	out := slices.Clone(items)
	if ctrl == nil || len(out) < 2 {
		return out
	}
	ranks := make([]int, len(out))
	for i, item := range out {
		if k, ok := keyOf(item); ok {
			ranks[i] = adaptiveHealthTier(ctrl.Snapshot(k, now), now)
		}
	}
	type indexed struct {
		item T
		rank int
	}
	wrapped := make([]indexed, len(out))
	for i, item := range out {
		wrapped[i] = indexed{item: item, rank: ranks[i]}
	}
	slices.SortStableFunc(wrapped, func(a, b indexed) int {
		return a.rank - b.rank
	})
	for i, w := range wrapped {
		out[i] = w.item
	}
	return out
}

// RankPoolByAdaptive stably orders two-layer pool candidates by live Adaptive
// health while respecting FallbackOnly:
//   - Healthy/probing primaries (0) and degraded primaries (1) stay ahead of
//     healthy fallback-only legs (2) so fallbacks never steal healthy traffic.
//   - Saturated (3) or cooling-down (6) primaries yield to healthy fallbacks (2).
//   - Equal-rank candidates keep their deterministic weighted + priority-drain order.
func RankPoolByAdaptive[K comparable, T any](ctrl *Adaptive[K], now time.Time, candidates []PoolCandidate[T], keyOf func(PoolCandidate[T]) (K, bool)) []PoolCandidate[T] {
	out := slices.Clone(candidates)
	if ctrl == nil || len(out) < 2 {
		return out
	}
	type indexed struct {
		cand PoolCandidate[T]
		rank int
	}
	wrapped := make([]indexed, len(out))
	for i, cand := range out {
		tier := 0
		if k, ok := keyOf(cand); ok {
			tier = adaptiveHealthTier(ctrl.Snapshot(k, now), now)
		}
		var rank int
		if cand.Leg.FallbackOnly {
			switch tier {
			case 0:
				rank = 2
			case 1:
				rank = 4
			case 2:
				rank = 5
			default:
				rank = 7
			}
		} else {
			switch tier {
			case 0:
				rank = 0
			case 1:
				rank = 1
			case 2:
				rank = 3
			default:
				rank = 6
			}
		}
		wrapped[i] = indexed{cand: cand, rank: rank}
	}
	slices.SortStableFunc(wrapped, func(a, b indexed) int {
		return a.rank - b.rank
	})
	for i, w := range wrapped {
		out[i] = w.cand
	}
	return out
}
