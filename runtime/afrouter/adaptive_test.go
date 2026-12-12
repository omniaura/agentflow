package afrouter

import (
	"net/http"
	"testing"
	"time"
)

func TestAdaptive(t *testing.T) {
	var a Adaptive[string]
	now := time.Now().UTC().Truncate(time.Second)
	start := func() func(time.Time, Result) { return a.Acquire("a", now, 2, 3) }
	x, y := start(), start()
	if start() != nil {
		t.Fatal("limit")
	}
	x(now, Result{Status: 429, RetryAfter: "30"})
	y(now, Result{Status: 200})
	now = now.Add(29 * time.Second)
	if start() != nil || a.Snapshot("b", now).Samples != 0 {
		t.Fatal("cooldown or scope")
	}
	now = now.Add(time.Second)
	probe := start()
	if probe == nil || start() != nil {
		t.Fatal("probe")
	}
	probe(now, Result{Ignore: true})
	start()(now.Add(time.Second), Result{Status: 200, Units: 50})
	s := a.Snapshot("a", now)
	if s.Limit != 2 || s.Active != 0 || s.Rate != 50 || s.Quality <= 0 || s.Quality >= 1 || !s.Until.IsZero() {
		t.Fatal(s)
	}
	start()(now, Result{Status: 403})
	if a.Snapshot("a", now).Until != now.Add(5*time.Minute) {
		t.Fatal("auth")
	}
	if backoff(Result{Status: 503, RetryAfter: now.Add(time.Minute).Format(http.TimeFormat)}, 0, now) != time.Minute {
		t.Fatal("date")
	}
	if backoff(Result{Status: 400}, 0, now) != 0 {
		t.Fatal("request error")
	}
}
