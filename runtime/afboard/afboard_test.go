package afboard

import (
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"
)

var now = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func live(id string) Claim    { return Claim{ID: id, Until: now.Add(time.Minute)} }
func expired(id string) Claim { return Claim{ID: id, Until: now.Add(-time.Minute)} }

func TestCheck(t *testing.T) {
	b := Blockers{"c": {"b"}, "b": {"a"}, "x": {"a"}}
	for _, tc := range []struct {
		name, task, blocker string
		want                error
	}{
		{"itself", "a", "a", ErrSelf},
		{"direct cycle", "a", "b", ErrCycle},
		{"cycle through another", "a", "c", ErrCycle},
		{"already there", "c", "b", nil},
		{"diamond", "c", "x", nil},
		{"unrelated", "new", "c", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := b.Check(tc.task, tc.blocker); !errors.Is(err, tc.want) {
				t.Errorf("Check(%s, %s) = %v, want %v", tc.task, tc.blocker, err, tc.want)
			}
		})
	}
}

// Stored edges should never hold a cycle, but a walk over one that does must
// still end.
func TestCheckEndsOnStoredCycle(t *testing.T) {
	b := Blockers{"a": {"b"}, "b": {"a"}}
	if err := b.Check("new", "a"); err != nil {
		t.Errorf("Check = %v", err)
	}
}

func TestCheckLongChain(t *testing.T) {
	b := Blockers{}
	for i := range 20000 {
		b[strconv.Itoa(i)] = []string{strconv.Itoa(i + 1)}
	}
	if err := b.Check("20000", "0"); !errors.Is(err, ErrCycle) {
		t.Errorf("Check = %v, want ErrCycle", err)
	}
}

func TestReady(t *testing.T) {
	tasks := []Task{
		{ID: "free"},
		{ID: "finished", State: Finished},
		{ID: "claimed", Claim: live("1")},
		{ID: "claimed by a crashed agent", State: Started, Claim: expired("2")},
		{ID: "started by hand", State: Started},
		{ID: "blocked"},
		{ID: "half unblocked"},
		{ID: "unblocked"},
		{ID: "blocker deleted"},
	}
	b := Blockers{
		"blocked":         {"free"},
		"half unblocked":  {"finished", "claimed"},
		"unblocked":       {"finished"},
		"blocker deleted": {"gone"},
	}
	var got []string
	for _, task := range Ready(tasks, b, now) {
		got = append(got, task.ID)
	}
	want := []string{"free", "claimed by a crashed agent", "unblocked", "blocker deleted"}
	if !slices.Equal(got, want) {
		t.Errorf("Ready = %q, want %q", got, want)
	}
}

func TestTake(t *testing.T) {
	for _, tc := range []struct {
		name    string
		task    Task
		blocked bool
		want    error
	}{
		{"open", Task{}, false, nil},
		{"blocked", Task{}, true, ErrBlocked},
		{"finished", Task{State: Finished}, false, ErrFinished},
		{"held", Task{State: Started, Claim: live("other")}, false, ErrHeld},
		{"held by the same claim", Task{State: Started, Claim: live("mine")}, false, ErrHeld},
		{"started by hand", Task{State: Started}, false, ErrHeld},
		{"claim ran out", Task{State: Started, Claim: expired("other")}, false, nil},
		{"runs out this instant", Task{State: Started, Claim: Claim{ID: "other", Until: now}}, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Lease{}.Take(tc.task, tc.blocked, "mine", now, 0)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Take error = %v, want %v", err, tc.want)
			}
			want := Claim{}
			if tc.want == nil {
				want = Claim{ID: "mine", Until: now.Add(DefaultLease.Default)}
			}
			if got != want {
				t.Errorf("Take = %+v, want %+v", got, want)
			}
		})
	}
}

func TestRenew(t *testing.T) {
	for _, tc := range []struct {
		name string
		task Task
		id   string
		want error
	}{
		{"holder", Task{State: Started, Claim: live("mine")}, "mine", nil},
		{"ran out, nobody took over", Task{State: Started, Claim: expired("mine")}, "mine", nil},
		{"taken over", Task{State: Started, Claim: live("other")}, "mine", ErrClaimLost},
		{"released", Task{}, "mine", ErrClaimLost},
		{"no id", Task{}, "", ErrClaimLost},
		{"finished", Task{State: Finished, Claim: live("mine")}, "mine", ErrClaimLost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Lease{}.Renew(tc.task, tc.id, now, 10*time.Minute)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Renew error = %v, want %v", err, tc.want)
			}
			if tc.want == nil && !got.Until.Equal(now.Add(10*time.Minute)) {
				t.Errorf("Until = %v", got.Until)
			}
		})
	}
}

func TestLeaseFor(t *testing.T) {
	custom := Lease{Default: 5 * time.Hour, Min: 2 * time.Hour, Max: 6 * time.Hour}
	for _, tc := range []struct {
		name       string
		lease      Lease
		want, held time.Duration
	}{
		{"default", Lease{}, 0, 30 * time.Minute},
		{"negative", Lease{}, -time.Hour, 30 * time.Minute},
		{"too short", Lease{}, time.Second, time.Minute},
		{"too long", Lease{}, 100 * time.Hour, 4 * time.Hour},
		{"asked for", Lease{}, time.Hour, time.Hour},
		{"custom default", custom, 0, 5 * time.Hour},
		{"custom minimum above the default maximum", Lease{Min: 8 * time.Hour}, 0, 8 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.lease.For(tc.want); got != tc.held {
				t.Errorf("For(%v) = %v, want %v", tc.want, got, tc.held)
			}
		})
	}
}
