package afinbox

import (
	"encoding/json"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

func msg(id string, sec int) Message {
	return Message{ID: id, At: t0.Add(time.Duration(sec) * time.Second)}
}

func fixed(v int64) Rand { return func(int64) int64 { return v } }

var testPolicy = Policy{
	QuietGap:     10 * time.Minute,
	LoneDelayMin: 20 * time.Second,
	LoneDelayMax: 90 * time.Second,
	Debounce:     45 * time.Second,
	MaxWait:      4 * time.Minute,
	MaxBatch:     3,
	MinInterval:  90 * time.Second,
	MaxPerHour:   2,
	SeenLimit:    10,
}

func TestLoneMessageWaitsRandomDelay(t *testing.T) {
	p := testPolicy
	s := p.Observe(State{}, []Message{msg("a", 0)}, t0, fixed(int64(30*time.Second)))
	if want := t0.Add(50 * time.Second); !s.FireAt.Equal(want) {
		t.Fatalf("FireAt = %v, want %v", s.FireAt, want)
	}
	if _, _, ok := p.Take(s, t0.Add(49*time.Second)); ok {
		t.Fatal("took before the delay elapsed")
	}
	b, s, ok := p.Take(s, t0.Add(50*time.Second))
	if !ok || b.Reason != "lone" || len(b.Messages) != 1 {
		t.Fatalf("Take = %+v ok=%v", b, ok)
	}
	if len(s.Pending) != 0 || !s.FireAt.IsZero() || len(s.Turns) != 1 {
		t.Fatalf("state not cleared: %+v", s)
	}
}

func TestLoneDelayStaysInBounds(t *testing.T) {
	p := testPolicy
	for _, r := range []int64{0, int64(70 * time.Second)} {
		s := p.Observe(State{}, []Message{msg("a", 0)}, t0, fixed(r))
		d := s.FireAt.Sub(t0)
		if d < p.LoneDelayMin || d > p.LoneDelayMax {
			t.Fatalf("delay %v outside [%v,%v]", d, p.LoneDelayMin, p.LoneDelayMax)
		}
	}
}

func TestBurstDebouncesIntoOneTurnCappedByMaxWait(t *testing.T) {
	p := testPolicy
	p.MaxBatch = 100
	s := p.Observe(State{}, []Message{msg("a", 0)}, t0, fixed(int64(70*time.Second)))
	// A message every 30s keeps pushing the turn back until MaxWait.
	for i := 1; i <= 7; i++ {
		now := t0.Add(time.Duration(i*30) * time.Second)
		if _, _, ok := p.Take(s, now); ok {
			t.Fatalf("turn ran mid-burst at %v", now)
		}
		s = p.Observe(s, []Message{msg(string(rune('a'+i)), i*30)}, now, fixed(0))
		if s.FireAt.After(t0.Add(p.MaxWait)) {
			t.Fatalf("FireAt %v beyond MaxWait", s.FireAt)
		}
	}
	b, _, ok := p.Take(s, t0.Add(p.MaxWait))
	if !ok || b.Reason != "max_wait" {
		t.Fatalf("Take = %+v ok=%v", b, ok)
	}
	if len(b.Messages) != 8 {
		t.Fatalf("batch size = %d, want all 8 observed by MaxWait", len(b.Messages))
	}
}

func TestQuietBurstFiresAfterDebounce(t *testing.T) {
	p := testPolicy
	s := p.Observe(State{}, []Message{msg("a", 0), msg("b", 5)}, t0.Add(5*time.Second), fixed(0))
	if s.Lone {
		t.Fatal("two messages in one read are a burst")
	}
	if want := t0.Add(50 * time.Second); !s.FireAt.Equal(want) {
		t.Fatalf("FireAt = %v, want %v", s.FireAt, want)
	}
	b, _, ok := p.Take(s, t0.Add(50*time.Second))
	if !ok || b.Reason != "burst" || len(b.Messages) != 2 {
		t.Fatalf("Take = %+v ok=%v", b, ok)
	}
}

func TestMaxBatchKeepsNewestAndCountsDropped(t *testing.T) {
	p := testPolicy
	s := p.Observe(State{}, []Message{msg("a", 0), msg("b", 1), msg("c", 2), msg("d", 3), msg("e", 4)}, t0.Add(4*time.Second), fixed(0))
	if len(s.Pending) != 3 || s.Pending[0].ID != "c" || s.Dropped != 2 {
		t.Fatalf("pending = %+v dropped=%d", s.Pending, s.Dropped)
	}
	b, _, _ := p.Take(s, s.FireAt)
	if b.Dropped != 2 {
		t.Fatalf("batch dropped = %d", b.Dropped)
	}
}

func TestDedupeIgnoresRepeatedReads(t *testing.T) {
	p := testPolicy
	read := []Message{msg("a", 0)}
	s := p.Observe(State{}, read, t0, fixed(0))
	fire := s.FireAt
	s = p.Observe(s, read, t0.Add(10*time.Second), fixed(0))
	if len(s.Pending) != 1 || !s.FireAt.Equal(fire) {
		t.Fatalf("repeat read changed state: %+v", s)
	}
	b, s, _ := p.Take(s, fire)
	if len(b.Messages) != 1 {
		t.Fatal("expected one message")
	}
	s = p.Observe(s, read, fire.Add(time.Second), fixed(0))
	if len(s.Pending) != 0 {
		t.Fatal("answered message was queued again")
	}
}

func TestOwnMessagesNeverTriggerAndClearAnswered(t *testing.T) {
	p := testPolicy
	own := Message{ID: "me", At: t0, Self: true}
	s := p.Observe(State{}, []Message{own}, t0, fixed(0))
	if len(s.Pending) != 0 || !s.FireAt.IsZero() {
		t.Fatalf("own message scheduled a turn: %+v", s)
	}
	s = p.Observe(s, []Message{msg("q", 10)}, t0.Add(10*time.Second), fixed(0))
	if len(s.Pending) != 1 {
		t.Fatal("question not pending")
	}
	// The person answers in the channel themselves before Ditto does.
	s = p.Observe(s, []Message{{ID: "me2", At: t0.Add(20 * time.Second), Self: true}}, t0.Add(20*time.Second), fixed(0))
	if len(s.Pending) != 0 || !s.FireAt.IsZero() {
		t.Fatalf("answered question still pending: %+v", s)
	}
}

func TestRateLimitDefersTurns(t *testing.T) {
	p := testPolicy
	s := State{Turns: []time.Time{t0}}
	s = p.Observe(s, []Message{msg("a", 1)}, t0.Add(time.Second), fixed(0))
	_, s, ok := p.Take(s, s.FireAt)
	if ok {
		t.Fatal("MinInterval not enforced")
	}
	if want := t0.Add(p.MinInterval); !s.FireAt.Equal(want) {
		t.Fatalf("deferred FireAt = %v, want %v", s.FireAt, want)
	}
	_, s, ok = p.Take(s, s.FireAt)
	if !ok {
		t.Fatal("turn should run at the allowed time")
	}
	// MaxPerHour = 2: the third turn waits for the first to age out.
	s = p.Observe(s, []Message{msg("b", 200)}, t0.Add(200*time.Second), fixed(0))
	_, s, ok = p.Take(s, s.FireAt)
	if ok {
		t.Fatal("MaxPerHour not enforced")
	}
	if want := t0.Add(time.Hour); !s.FireAt.Equal(want) {
		t.Fatalf("hourly FireAt = %v, want %v", s.FireAt, want)
	}
}

func TestPrimeSkipsBacklog(t *testing.T) {
	p := testPolicy
	s := p.Prime(State{}, []Message{msg("old1", 0), msg("old2", 1)})
	if len(s.Pending) != 0 || !s.FireAt.IsZero() {
		t.Fatal("prime scheduled a turn")
	}
	s = p.Observe(s, []Message{msg("old1", 0), msg("old2", 1), msg("new", 30)}, t0.Add(30*time.Second), fixed(0))
	if len(s.Pending) != 1 || s.Pending[0].ID != "new" || s.Lone {
		t.Fatalf("pending = %+v lone=%v", s.Pending, s.Lone)
	}
}

func TestSeenLimitBounded(t *testing.T) {
	p := testPolicy
	var s State
	for i := range 30 {
		s = p.Prime(s, []Message{msg(string(rune('A'+i)), i)})
	}
	if len(s.Seen) != p.SeenLimit {
		t.Fatalf("seen = %d", len(s.Seen))
	}
}

func TestStateRoundTripsJSON(t *testing.T) {
	p := testPolicy
	s := p.Observe(State{}, []Message{msg("a", 0)}, t0, fixed(0))
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var back State
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if !back.FireAt.Equal(s.FireAt) || len(back.Pending) != 1 || !back.Lone {
		t.Fatalf("round trip = %+v", back)
	}
}

func TestNormalizeRepairsPolicy(t *testing.T) {
	p := Policy{LoneDelayMin: 5 * time.Minute, LoneDelayMax: time.Minute, Debounce: time.Hour, MaxWait: time.Minute}.Normalize()
	if p.LoneDelayMin != time.Minute || p.LoneDelayMax != 5*time.Minute {
		t.Fatalf("lone bounds = %v..%v", p.LoneDelayMin, p.LoneDelayMax)
	}
	if p.MaxWait != time.Hour {
		t.Fatalf("MaxWait = %v", p.MaxWait)
	}
	if p.MaxBatch != Defaults.MaxBatch || p.MaxPerHour != Defaults.MaxPerHour {
		t.Fatal("defaults not applied")
	}
}

func TestOlderMessageInLaterReadKeepsNewestUnderMaxBatch(t *testing.T) {
	p := testPolicy
	p.MaxBatch = 2
	s := p.Observe(State{}, []Message{msg("b", 20), msg("c", 30)}, t0.Add(30*time.Second), fixed(0))
	s = p.Observe(s, []Message{msg("a", 10)}, t0.Add(31*time.Second), fixed(0))
	if len(s.Pending) != 2 || s.Pending[0].ID != "b" || s.Pending[1].ID != "c" || s.Dropped != 1 {
		t.Fatalf("pending = %+v dropped=%d", s.Pending, s.Dropped)
	}
}

func TestBurstSurvivesMaxBatchOfOne(t *testing.T) {
	p := testPolicy
	p.MaxBatch = 1
	s := p.Observe(State{}, []Message{msg("a", 0)}, t0, fixed(0))
	s = p.Observe(s, []Message{msg("b", 5)}, t0.Add(5*time.Second), fixed(0))
	if s.Lone {
		t.Fatal("two messages are a burst even when only one is kept")
	}
	if want := t0.Add(50 * time.Second); !s.FireAt.Equal(want) {
		t.Fatalf("FireAt = %v, want burst debounce %v", s.FireAt, want)
	}
}

func TestLoneDelayNotShortenedByMaxWait(t *testing.T) {
	p := Policy{LoneDelayMin: 60 * time.Second, LoneDelayMax: 90 * time.Second, Debounce: 45 * time.Second, MaxWait: 45 * time.Second}
	s := p.Observe(State{}, []Message{msg("a", 0)}, t0, fixed(0))
	if want := t0.Add(60 * time.Second); !s.FireAt.Equal(want) {
		t.Fatalf("FireAt = %v, want lone delay %v", s.FireAt, want)
	}
}

func TestZeroMinIntervalTakesDefault(t *testing.T) {
	if got := (Policy{}).Normalize().MinInterval; got != Defaults.MinInterval {
		t.Fatalf("MinInterval = %v", got)
	}
	if got := (Policy{MinInterval: -1}).Normalize().MinInterval; got != 0 {
		t.Fatalf("negative MinInterval = %v, want disabled", got)
	}
}

func TestOwnMessageCutoffPersistsAcrossReads(t *testing.T) {
	p := testPolicy
	s := p.Observe(State{}, []Message{{ID: "me", At: t0.Add(20 * time.Second), Self: true}}, t0.Add(20*time.Second), fixed(0))
	s = p.Observe(s, []Message{msg("q", 10)}, t0.Add(21*time.Second), fixed(0))
	if len(s.Pending) != 0 || !s.FireAt.IsZero() {
		t.Fatalf("message the owner already followed was queued: %+v", s)
	}
	s = p.Observe(s, []Message{msg("later", 30)}, t0.Add(30*time.Second), fixed(0))
	if len(s.Pending) != 1 {
		t.Fatal("a newer message must stay eligible")
	}
}

func TestPrimedHistoryStaysHandledAfterSeenEviction(t *testing.T) {
	p := testPolicy
	p.SeenLimit = 2
	history := []Message{msg("a", 0), msg("b", 1), msg("c", 2)}
	s := p.Prime(State{}, history)
	s = p.Observe(s, history, t0.Add(time.Minute), fixed(0))
	if _, _, ok := p.Take(s, t0.Add(time.Hour)); ok || len(s.Pending) != 0 {
		t.Fatalf("evicted primed history was queued: %+v", s.Pending)
	}
}

func TestEchoNeitherTriggersNorClearsPending(t *testing.T) {
	p := testPolicy
	s := p.Observe(State{}, []Message{msg("q1", 0)}, t0, fixed(0))
	_, s, _ = p.Take(s, s.FireAt)
	// Someone asks while the agent is replying; the agent's reply lands after.
	s = p.Observe(s, []Message{msg("q2", 25), {ID: "reply", At: t0.Add(30 * time.Second), Echo: true}}, t0.Add(30*time.Second), fixed(0))
	if len(s.Pending) != 1 || s.Pending[0].ID != "q2" {
		t.Fatalf("echo cleared an unseen question: %+v", s.Pending)
	}
	s2 := p.Observe(State{}, []Message{{ID: "e", At: t0, Echo: true}}, t0, fixed(0))
	if len(s2.Pending) != 0 || !s2.FireAt.IsZero() {
		t.Fatal("echo triggered a turn")
	}
}
