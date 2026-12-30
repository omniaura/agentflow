// Package afboard holds the rules for one task board that several agents
// share: what blocks what, what is ready to start, and who is working on it.
//
//   - A task can be blocked by other tasks. Blockers may not form a cycle,
//     because no task in a cycle could ever start.
//   - A task is ready when nothing unfinished blocks it and nobody holds it.
//     Readiness is always worked out from the board, never stored, so
//     finishing a task frees the tasks behind it with no second write.
//   - An agent claims a task for a limited time. The first claim wins. The
//     holder renews while it works; a claim nobody renews runs out and the
//     task is ready again, so a crashed agent never keeps work for good.
//
// The package performs no I/O. A host keeps the board in its own storage,
// loads the rows a decision needs under a lock, asks this package, and writes
// the answer. Time is passed in, so behaviour is reproducible in tests.
package afboard

import (
	"errors"
	"slices"
	"time"
)

// Errors a decision returns. Match them with errors.Is.
var (
	// ErrSelf means a task was made to block itself.
	ErrSelf = errors.New("a task can't block itself")
	// ErrCycle means the blocker already waits, directly or not, on the task.
	ErrCycle = errors.New("that blocker already waits on this task")
	// ErrFinished means a finished task was claimed.
	ErrFinished = errors.New("the task is finished")
	// ErrBlocked means a task with an unfinished blocker was claimed.
	ErrBlocked = errors.New("the task is blocked")
	// ErrHeld means someone is working on the task: another claim is live, or
	// the task was started without a claim.
	ErrHeld = errors.New("the task is already being worked on")
	// ErrClaimLost means a claim was renewed or released that is no longer
	// the task's claim: it was released, or ran out and someone took over.
	ErrClaimLost = errors.New("this claim no longer holds the task")
)

// State is how far a task has come.
type State int

const (
	// Open is a task nobody has started.
	Open State = iota
	// Started is a task somebody is working on.
	Started
	// Finished is a task that is done or was given up. It blocks nothing.
	Finished
)

// Claim is one agent's hold on a task until a time. The zero Claim is no
// claim.
type Claim struct {
	// ID names this claim. It is chosen anew for every claim and handed to
	// the claimant, who shows it to renew or release. Two agents that act as
	// the same user hold different IDs, so one can't pass for the other.
	ID    string    `json:"id"`
	Until time.Time `json:"until"`
}

// Live reports whether the claim holds its task at now.
func (c Claim) Live(now time.Time) bool { return c.ID != "" && now.Before(c.Until) }

// Task is what the rules need to know of a task.
type Task struct {
	ID    string
	State State
	Claim Claim
}

// free reports whether nobody is working on the task. A task that was started
// without a claim belongs to whoever started it, who made no promise to renew,
// so only a claim that ran out makes a started task free again.
func (t Task) free(now time.Time) bool {
	switch t.State {
	case Open:
		return !t.Claim.Live(now)
	case Started:
		return t.Claim.ID != "" && !t.Claim.Live(now)
	default:
		return false
	}
}

// Blockers maps a task to the tasks that block it.
type Blockers map[string][]string

// Check reports whether blocker may be added to task's blockers: ErrSelf or
// ErrCycle if not. b must hold every edge reachable from blocker, or the whole
// board, and must not change until the new edge is stored: two edges that are
// each fine alone can close a cycle together.
func (b Blockers) Check(task, blocker string) error {
	if task == blocker {
		return ErrSelf
	}
	if b.waits(blocker, task) {
		return ErrCycle
	}
	return nil
}

// waits reports whether from waits on to through any number of blockers.
func (b Blockers) waits(from, to string) bool {
	seen := map[string]bool{from: true}
	queue := []string{from}
	for len(queue) > 0 {
		next := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		for _, id := range b[next] {
			if id == to {
				return true
			}
			if !seen[id] {
				seen[id] = true
				queue = append(queue, id)
			}
		}
	}
	return false
}

// Ready returns the tasks that can be started at now, in the order given.
// tasks must be the whole board: a blocker that is not in it no longer exists
// and blocks nothing.
func Ready(tasks []Task, b Blockers, now time.Time) []Task {
	unfinished := make(map[string]bool, len(tasks))
	for _, t := range tasks {
		unfinished[t.ID] = t.State != Finished
	}
	var out []Task
	for _, t := range tasks {
		blocked := slices.ContainsFunc(b[t.ID], func(id string) bool { return unfinished[id] })
		if !blocked && t.free(now) {
			out = append(out, t)
		}
	}
	return out
}

// Lease bounds how long a claim holds without being renewed. Zero fields take
// the values in DefaultLease.
type Lease struct {
	Default time.Duration `json:"default"`
	Min     time.Duration `json:"min"`
	Max     time.Duration `json:"max"`
}

// DefaultLease suits agents whose steps take minutes.
var DefaultLease = Lease{Default: 30 * time.Minute, Min: time.Minute, Max: 4 * time.Hour}

// For returns how long a claim asked for want lasts: Default when want is
// zero or negative, else want held between Min and Max.
func (l Lease) For(want time.Duration) time.Duration {
	if l.Min <= 0 {
		l.Min = DefaultLease.Min
	}
	if l.Max <= 0 {
		l.Max = max(DefaultLease.Max, l.Min)
	}
	if l.Default <= 0 {
		l.Default = DefaultLease.Default
	}
	if want <= 0 {
		want = l.Default
	}
	return min(max(want, l.Min), l.Max)
}

// Take claims t for a new claim id. blocked says whether an unfinished task
// blocks t. The caller must hold t's row locked from reading it until the
// claim is stored; that lock is what makes the first claim win.
func (l Lease) Take(t Task, blocked bool, id string, now time.Time, want time.Duration) (Claim, error) {
	switch {
	case t.State == Finished:
		return Claim{}, ErrFinished
	case !t.free(now):
		return Claim{}, ErrHeld
	case blocked:
		return Claim{}, ErrBlocked
	}
	return Claim{ID: id, Until: now.Add(l.For(want))}, nil
}

// Renew extends the claim id on t, counted from now. A claim that ran out can
// still be renewed while nobody has taken over, so a slow holder keeps work it
// alone has been doing.
func (l Lease) Renew(t Task, id string, now time.Time, want time.Duration) (Claim, error) {
	if err := t.Holds(id); err != nil {
		return Claim{}, err
	}
	return Claim{ID: id, Until: now.Add(l.For(want))}, nil
}

// Holds reports whether id is t's claim, which is what renewing or releasing
// it needs: nil, or ErrClaimLost.
func (t Task) Holds(id string) error {
	if id == "" || t.Claim.ID != id || t.State == Finished {
		return ErrClaimLost
	}
	return nil
}
