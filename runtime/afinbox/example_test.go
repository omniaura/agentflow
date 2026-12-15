package afinbox_test

import (
	"fmt"
	"time"

	"github.com/omniaura/agentflow/runtime/afinbox"
)

// A host polls a channel, feeds what it read to Observe, and runs one agent
// turn whenever Take returns a batch. State is stored between polls.
func Example() {
	p := afinbox.Defaults
	start := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	half := func(n int64) int64 { return n / 2 }

	var s afinbox.State
	// First read of a newly watched channel: history is not answered.
	s = p.Prime(s, []afinbox.Message{{ID: "old", At: start.Add(-time.Hour)}})

	// A lone question arrives after a quiet hour.
	s = p.Observe(s, []afinbox.Message{{ID: "q1", At: start}}, start, half)
	fmt.Println("lone reply due after", s.FireAt.Sub(start))

	// Two follow-ups turn it into a burst, debounced into one turn.
	now := start.Add(30 * time.Second)
	s = p.Observe(s, []afinbox.Message{
		{ID: "q2", At: now},
		{ID: "q3", At: now},
	}, now, half)

	if _, _, ok := p.Take(s, now); !ok {
		fmt.Println("still collecting")
	}
	b, s, _ := p.Take(s, s.FireAt)
	fmt.Println(b.Reason, len(b.Messages), "messages in one turn")
	fmt.Println("next turn allowed after", p.NextAllowed(s).Sub(now.Add(p.Debounce)))
	// Output:
	// lone reply due after 55s
	// still collecting
	// burst 3 messages in one turn
	// next turn allowed after 1m30s
}
