// Package affleet selects workers for workflow fan-out. The host must verify
// membership, admission and device consent before offering any candidate,
// then recheck them when dispatching. Selection does not reserve a worker.
package affleet

import (
	"cmp"
	"crypto/sha256"
	"slices"
	"time"
)

// Candidate is an authorized, online worker and its latest capacity sample.
// ID must be stable across reconnects. Percentages are integers from 1 to 100.
// Zero, unknown, out of range and stale capacity are ineligible.
type Candidate struct {
	ID                    string
	ObservedAt            time.Time
	QuotaRemainingPercent int
	CPUFreePercent        int
	MemoryFreeMiB         int64
}

// Policy sets resource floors and the requested fan-out. All is explicit:
// a missing Count never causes a broadcast. All cannot be combined with Count.
type Policy struct {
	MaxAge       time.Duration
	MinMemoryMiB int64
	Count        int
	All          bool
}

// Select returns distinct worker IDs in descending capacity order. The score
// weights CPU and remaining subscription quota equally, with a bounded memory
// bonus up to four times the floor. Ties use rendezvous hashing by task to
// distribute comparable jobs and remain stable across discovery order changes.
// Duplicate IDs are rejected, including conflicting samples. A caller that
// requires the full Count should check the returned length before dispatching.
func (p Policy) Select(task string, now time.Time, candidates []Candidate) []string {
	if task == "" || now.IsZero() || p.MaxAge <= 0 || p.MinMemoryMiB <= 0 || p.Count < 0 || p.All != (p.Count == 0) {
		return nil
	}
	type rank struct {
		id    string
		score int
		tie   [32]byte
	}
	counts := make(map[string]int, len(candidates))
	for _, c := range candidates {
		counts[c.ID]++
	}
	ranks := make([]rank, 0, len(candidates))
	for _, c := range candidates {
		if c.ID == "" || counts[c.ID] != 1 || c.ObservedAt.IsZero() || c.ObservedAt.After(now) || now.Sub(c.ObservedAt) >= p.MaxAge ||
			c.QuotaRemainingPercent < 1 || c.QuotaRemainingPercent > 100 || c.CPUFreePercent < 1 || c.CPUFreePercent > 100 || c.MemoryFreeMiB < p.MinMemoryMiB {
			continue
		}
		score := c.QuotaRemainingPercent + c.CPUFreePercent + 5*int(min(4, c.MemoryFreeMiB/p.MinMemoryMiB))
		ranks = append(ranks, rank{id: c.ID, score: score, tie: sha256.Sum256([]byte(task + "\x00" + c.ID))})
	}
	slices.SortFunc(ranks, func(a, b rank) int {
		return cmp.Or(cmp.Compare(b.score, a.score), slices.Compare(a.tie[:], b.tie[:]), cmp.Compare(a.id, b.id))
	})
	if !p.All {
		ranks = ranks[:min(p.Count, len(ranks))]
	}
	ids := make([]string, len(ranks))
	for i, r := range ranks {
		ids[i] = r.id
	}
	return ids
}
