// Package afinbox decides when an agent should answer a busy chat channel.
//
// A host that watches a channel (Discord, Slack, a forum) feeds every message
// it reads to Policy.Observe and asks Policy.Take whether a turn is due. The
// policy turns many inbound messages into few agent turns:
//
//   - A lone message after a quiet channel waits a short randomized delay, so
//     replies arrive at a human pace instead of instantly.
//   - A burst is debounced: each new message pushes the turn back by Debounce,
//     but never past MaxWait after the burst started, and the whole burst is
//     handed to one turn.
//   - A batch holds at most MaxBatch messages; older overflow is counted, not
//     kept, so a flood cannot grow the agent's context without bound.
//   - Message IDs are deduplicated, so overlapping polls are harmless.
//   - The account's own messages never trigger a turn. A newer own message
//     drops pending messages it already followed, so a person typing in the
//     channel themselves is not answered twice.
//   - Turns are spaced by MinInterval and capped at MaxPerHour.
//
// The package performs no I/O and holds no secrets. State is plain JSON so a
// host can store it beside its own cursor and survive restarts; time and
// randomness are injected so behaviour is reproducible in tests.
package afinbox

import (
	"slices"
	"time"
)

// Message is one inbound message as seen by the host.
type Message struct {
	ID string    `json:"id"`
	At time.Time `json:"at"`
	// Self marks a message written by the watched account itself.
	Self bool `json:"self,omitzero"`
}

// Policy configures pacing. Zero fields take the defaults in Defaults.
type Policy struct {
	// QuietGap is how long the channel must be silent before the next message
	// counts as a lone message.
	QuietGap time.Duration `json:"quiet_gap"`
	// LoneDelayMin and LoneDelayMax bound the randomized wait before
	// answering a lone message.
	LoneDelayMin time.Duration `json:"lone_delay_min"`
	LoneDelayMax time.Duration `json:"lone_delay_max"`
	// Debounce is how long a burst must pause before its turn runs.
	Debounce time.Duration `json:"debounce"`
	// MaxWait caps how long the first message of a burst may wait.
	MaxWait time.Duration `json:"max_wait"`
	// MaxBatch caps how many messages one turn receives (newest kept).
	MaxBatch int `json:"max_batch"`
	// MinInterval is the minimum spacing between two turns.
	MinInterval time.Duration `json:"min_interval"`
	// MaxPerHour caps turns in any rolling hour.
	MaxPerHour int `json:"max_per_hour"`
	// SeenLimit is how many recent message IDs are remembered for dedupe.
	SeenLimit int `json:"seen_limit"`
}

// Defaults are conservative values for a public community channel.
var Defaults = Policy{
	QuietGap:     10 * time.Minute,
	LoneDelayMin: 20 * time.Second,
	LoneDelayMax: 90 * time.Second,
	Debounce:     45 * time.Second,
	MaxWait:      4 * time.Minute,
	MaxBatch:     25,
	MinInterval:  90 * time.Second,
	MaxPerHour:   12,
	SeenLimit:    500,
}

// Normalize fills zero or invalid fields from Defaults and orders the lone
// delay bounds.
func (p Policy) Normalize() Policy {
	d := Defaults
	if p.QuietGap <= 0 {
		p.QuietGap = d.QuietGap
	}
	if p.LoneDelayMin <= 0 {
		p.LoneDelayMin = d.LoneDelayMin
	}
	if p.LoneDelayMax <= 0 {
		p.LoneDelayMax = max(d.LoneDelayMax, p.LoneDelayMin)
	}
	if p.LoneDelayMax < p.LoneDelayMin {
		p.LoneDelayMin, p.LoneDelayMax = p.LoneDelayMax, p.LoneDelayMin
	}
	if p.Debounce <= 0 {
		p.Debounce = d.Debounce
	}
	if p.MaxWait <= 0 {
		p.MaxWait = d.MaxWait
	}
	if p.MaxWait < p.Debounce {
		p.MaxWait = p.Debounce
	}
	if p.MaxBatch <= 0 {
		p.MaxBatch = d.MaxBatch
	}
	if p.MinInterval < 0 {
		p.MinInterval = 0
	}
	if p.MaxPerHour <= 0 {
		p.MaxPerHour = d.MaxPerHour
	}
	if p.SeenLimit <= 0 {
		p.SeenLimit = d.SeenLimit
	}
	return p
}

// State is the durable per-channel aggregation state.
type State struct {
	Pending []Message `json:"pending,omitempty"`
	// Dropped counts pending messages discarded by MaxBatch since the last turn.
	Dropped int `json:"dropped,omitzero"`
	// Seen holds recent message IDs, oldest first.
	Seen []string `json:"seen,omitempty"`
	// LastMessageAt is the newest message time observed, own messages included.
	LastMessageAt time.Time `json:"last_message_at,omitzero"`
	// PendingSince is when the current batch started.
	PendingSince time.Time `json:"pending_since,omitzero"`
	// Lone records that the current batch started after a quiet channel.
	Lone bool `json:"lone,omitzero"`
	// FireAt is when the next turn is due; zero when nothing is pending.
	FireAt time.Time `json:"fire_at,omitzero"`
	// Turns holds the start times of turns in the last hour, oldest first.
	Turns []time.Time `json:"turns,omitempty"`
}

// Rand returns a uniform value in [0, n). math/rand/v2's Int64N fits.
type Rand func(n int64) int64

// Batch is the set of messages one turn should answer.
type Batch struct {
	Messages []Message `json:"messages"`
	// Dropped is how many older messages were omitted by MaxBatch.
	Dropped int `json:"dropped,omitzero"`
	// Reason is "lone", "burst" or "max_wait".
	Reason string `json:"reason"`
}

// Observe records newly read messages and returns the updated state. Messages
// may arrive in any order and may repeat earlier reads.
func (p Policy) Observe(s State, msgs []Message, now time.Time, rnd Rand) State {
	p = p.Normalize()
	s = s.clone()
	ordered := slices.Clone(msgs)
	slices.SortStableFunc(ordered, func(a, b Message) int { return a.At.Compare(b.At) })
	added := false
	for _, m := range ordered {
		if m.ID == "" || slices.Contains(s.Seen, m.ID) {
			continue
		}
		s.Seen = append(s.Seen, m.ID)
		quiet := s.LastMessageAt.IsZero() || m.At.Sub(s.LastMessageAt) >= p.QuietGap
		if m.At.After(s.LastMessageAt) {
			s.LastMessageAt = m.At
		}
		if m.Self {
			// The account already spoke after these; they need no answer.
			s.Pending = slices.DeleteFunc(s.Pending, func(q Message) bool { return !q.At.After(m.At) })
			continue
		}
		if len(s.Pending) == 0 {
			s.PendingSince = now
			s.Lone = quiet
			s.Dropped = 0
		}
		s.Pending = append(s.Pending, m)
		added = true
	}
	if over := len(s.Seen) - p.SeenLimit; over > 0 {
		s.Seen = slices.Delete(s.Seen, 0, over)
	}
	if over := len(s.Pending) - p.MaxBatch; over > 0 {
		s.Pending = slices.Delete(s.Pending, 0, over)
		s.Dropped += over
	}
	if len(s.Pending) == 0 {
		s.FireAt, s.PendingSince, s.Lone, s.Dropped = time.Time{}, time.Time{}, false, 0
		return s
	}
	if !added {
		return s
	}
	deadline := s.PendingSince.Add(p.MaxWait)
	switch {
	case s.Lone && len(s.Pending) == 1:
		s.FireAt = now.Add(p.loneDelay(rnd))
	default:
		s.Lone = false
		s.FireAt = later(s.FireAt, now.Add(p.Debounce))
	}
	if s.FireAt.After(deadline) {
		s.FireAt = deadline
	}
	return s
}

// Prime marks history as already handled without scheduling a turn. Call it
// with the first read of a newly watched channel so the backlog is not
// answered.
func (p Policy) Prime(s State, msgs []Message) State {
	p = p.Normalize()
	s = s.clone()
	for _, m := range msgs {
		if m.ID == "" || slices.Contains(s.Seen, m.ID) {
			continue
		}
		s.Seen = append(s.Seen, m.ID)
		if m.At.After(s.LastMessageAt) {
			s.LastMessageAt = m.At
		}
	}
	if over := len(s.Seen) - p.SeenLimit; over > 0 {
		s.Seen = slices.Delete(s.Seen, 0, over)
	}
	return s
}

// Take returns the due batch and the state after it, or ok=false when no turn
// should run yet. When only the rate limit blocks a due batch, the returned
// state moves FireAt to the earliest allowed time.
func (p Policy) Take(s State, now time.Time) (Batch, State, bool) {
	p = p.Normalize()
	s = s.clone()
	s.Turns = slices.DeleteFunc(s.Turns, func(t time.Time) bool { return now.Sub(t) >= time.Hour })
	if len(s.Pending) == 0 || s.FireAt.IsZero() || now.Before(s.FireAt) {
		return Batch{}, s, false
	}
	if allowed := p.nextAllowed(s); now.Before(allowed) {
		s.FireAt = allowed
		return Batch{}, s, false
	}
	reason := "burst"
	switch {
	case s.Lone:
		reason = "lone"
	case !s.PendingSince.IsZero() && !now.Before(s.PendingSince.Add(p.MaxWait)):
		reason = "max_wait"
	}
	b := Batch{Messages: s.Pending, Dropped: s.Dropped, Reason: reason}
	s.Pending, s.Dropped, s.FireAt, s.PendingSince, s.Lone = nil, 0, time.Time{}, time.Time{}, false
	s.Turns = append(s.Turns, now)
	return b, s, true
}

// NextAllowed reports the earliest time the rate limit admits another turn.
func (p Policy) NextAllowed(s State) time.Time {
	return p.Normalize().nextAllowed(s)
}

func (p Policy) nextAllowed(s State) time.Time {
	var t time.Time
	if n := len(s.Turns); n > 0 {
		t = s.Turns[n-1].Add(p.MinInterval)
		if n >= p.MaxPerHour {
			t = later(t, s.Turns[n-p.MaxPerHour].Add(time.Hour))
		}
	}
	return t
}

func (p Policy) loneDelay(rnd Rand) time.Duration {
	span := int64(p.LoneDelayMax - p.LoneDelayMin)
	if span <= 0 || rnd == nil {
		return p.LoneDelayMin
	}
	return p.LoneDelayMin + time.Duration(rnd(span+1))
}

func (s State) clone() State {
	s.Pending = slices.Clone(s.Pending)
	s.Seen = slices.Clone(s.Seen)
	s.Turns = slices.Clone(s.Turns)
	return s
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
