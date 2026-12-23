package afrouter

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Adaptive limits concurrent work independently per caller-defined route.
// Use a bounded set of identities including model, transport and credential
// scope. The zero value is ready to use. Never copy after first use.
type Adaptive[K comparable] struct {
	mu     sync.Mutex
	routes map[K]*window
	sweep  time.Time
}

type window struct {
	Stats
	updated          time.Time
	credit, failures int
	generation       uint64
}

// Stats reports exponentially smoothed service time, useful units per
// second and fraction of usable completions. Zero samples means unknown.
type Stats struct {
	Active, Limit, Samples int
	Latency                time.Duration
	Rate, Quality          float64
	Until                  time.Time
	Probing                bool
}

// Result describes one completed attempt. Ignore local admission refusals,
// caller cancellation and request errors unrelated to provider health.
type Result struct {
	Status     int
	RetryAfter string
	Units      int
	Ignore     bool
}

func (a *Adaptive[K]) lookup(k K, now time.Time) *window {
	if a.routes == nil {
		a.routes = make(map[K]*window)
	}
	if !now.Before(a.sweep) {
		for key, w := range a.routes {
			if w.Active == 0 && !now.Before(w.Until) && now.Sub(w.updated) > 30*time.Minute {
				delete(a.routes, key)
			}
		}
		a.sweep = now.Add(time.Minute)
	}
	return a.routes[k]
}

// Snapshot reads the latest route measurements without reserving capacity.
func (a *Adaptive[K]) Snapshot(k K, now time.Time) Stats {
	a.mu.Lock()
	defer a.mu.Unlock()
	if w := a.lookup(k, now); w != nil {
		return w.Stats
	}
	return Stats{}
}

// Acquire reserves capacity or returns nil. Call the returned function once
// on completion. After cooldown only one real request probes the route.
// Concurrent successes from before a failure cannot clear its cooldown.
func (a *Adaptive[K]) Acquire(k K, now time.Time, initial, ceiling int) func(time.Time, Result) {
	done, _ := a.AcquireWithOverflow(k, now, initial, ceiling, false)
	return done
}

// AcquireWithOverflow reserves capacity like Acquire, and when allowOverflow is
// true permits an untracked dispatch if the lane's concurrency window is full
// (never while the lane is cooling down or probing). The returned callback
// records cooldowns on failure without mutating the tracked Active count.
func (a *Adaptive[K]) AcquireWithOverflow(k K, now time.Time, initial, ceiling int, allowOverflow bool) (func(time.Time, Result), bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w := a.lookup(k, now)
	if ceiling < 1 {
		return nil, false
	}
	if w == nil {
		w = &window{Stats: Stats{Limit: max(1, min(initial, ceiling))}}
		a.routes[k] = w
	} else if w.Limit == 0 {
		w.Limit = max(1, min(initial, ceiling))
	}
	if now.Before(w.Until) || w.Probing {
		return nil, false
	}
	if w.Active >= min(w.Limit, ceiling) {
		if !allowOverflow {
			return nil, false
		}
		w.updated = now
		gen := w.generation
		return func(end time.Time, r Result) {
			a.mu.Lock()
			defer a.mu.Unlock()
			w.updated = end
			if r.Ignore {
				return
			}
			good := r.Status >= 200 && r.Status < 300
			if good {
				return
			}
			delay := backoff(r, w.failures, end)
			if delay == 0 {
				return
			}
			if gen == w.generation {
				w.generation++
				w.failures++
				w.credit = 0
				w.Limit = max(1, w.Limit/2)
			}
			if until := end.Add(delay); until.After(w.Until) {
				w.Until = until
			}
		}, true
	}
	probe := !w.Until.IsZero()
	w.Probing = probe
	w.Active++
	w.updated = now
	gen := w.generation
	return func(end time.Time, r Result) {
		a.mu.Lock()
		defer a.mu.Unlock()
		w.Active--
		if probe {
			w.Probing = false
		}
		w.updated = end
		if r.Ignore {
			return
		}
		good := r.Status >= 200 && r.Status < 300
		delay := backoff(r, w.failures, end)
		if !good && delay == 0 {
			return
		}
		alpha := 0.2
		if w.Samples == 0 {
			alpha = 1
		}
		w.Samples++
		w.Quality *= 1 - alpha
		if good {
			w.Quality += alpha
			if d := end.Sub(now); d > 0 {
				if w.Latency == 0 {
					alpha = 1
				}
				w.Latency += time.Duration(alpha * float64(d-w.Latency))
				if r.Units > 0 {
					w.Rate += alpha * (float64(r.Units)/d.Seconds() - w.Rate)
				}
			}
			if gen != w.generation {
				return
			}
			w.Until = time.Time{}
			w.failures = 0
			if w.Active+1 >= w.Limit {
				w.credit++
			}
			if w.credit >= w.Limit {
				w.Limit = min(ceiling, w.Limit+1)
				w.credit = 0
			}
			return
		}
		if gen == w.generation {
			w.generation++
			w.failures++
			w.credit = 0
			w.Limit = max(1, w.Limit/2)
		}
		if until := end.Add(delay); until.After(w.Until) {
			w.Until = until
		}
	}, false
}

// RecordOutcome records a completed attempt without imposing a concurrency
// limit. Use it for cooldown-only tracking (such as sticky multi-key drain)
// where exhausted or rate-limited keys should cool down and recover cleanly.
func (a *Adaptive[K]) RecordOutcome(k K, now time.Time, r Result) {
	if r.Ignore {
		return
	}
	good := r.Status >= 200 && r.Status < 300
	a.mu.Lock()
	defer a.mu.Unlock()
	w := a.lookup(k, now)
	if w == nil {
		w = &window{}
		a.routes[k] = w
	}
	delay := time.Duration(0)
	if !good {
		delay = backoff(r, w.failures, now)
		if delay == 0 {
			return
		}
	}
	w.updated = now
	alpha := 0.2
	if w.Samples == 0 {
		alpha = 1
	}
	w.Samples++
	w.Quality *= 1 - alpha
	if good {
		w.Quality += alpha
		if !now.Before(w.Until) {
			w.Until = time.Time{}
			w.failures = 0
		}
		return
	}
	w.generation++
	w.failures++
	if until := now.Add(delay); until.After(w.Until) {
		w.Until = until
	}
}

func backoff(r Result, failures int, now time.Time) time.Duration {
	d := time.Second << min(failures, 6)
	switch r.Status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusPaymentRequired:
		d = 5 * time.Minute
	case http.StatusTooManyRequests:
		d *= 2
	default:
		if r.Status != 0 && r.Status != 408 && r.Status < 500 {
			return 0
		}
	}
	hint := strings.TrimSpace(r.RetryAfter)
	if seconds, err := strconv.ParseUint(hint, 10, 64); err == nil {
		d = max(d, time.Duration(min(seconds, uint64(math.MaxInt32)))*time.Second)
	} else if t, err := http.ParseTime(hint); err == nil {
		d = max(d, t.Sub(now))
	}
	return min(d, 24*time.Hour)
}
